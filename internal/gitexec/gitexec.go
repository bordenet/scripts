package gitexec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// run executes a git command in dir with the given args.
// Returns stdout as string (trimmed), or error.
func run(ctx context.Context, dir string, args ...string) (string, error) {
	return runInput(ctx, dir, "", args...)
}

// runInput is run with stdin set to input (empty input means no stdin).
func runInput(ctx context.Context, dir, input string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if input != "" {
		cmd.Stdin = strings.NewReader(input)
	}
	cmd.WaitDelay = 5 * time.Second // force-close pipes if child procs outlive the cancelled context
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		// Use $HOME (shell-expanded at runtime) rather than os.Getenv("HOME")
		// so spaces in the home path don't break SSH option parsing.
		"GIT_SSH_COMMAND=ssh -oBatchMode=yes -oControlMaster=auto -oControlPath=$HOME/.ssh/cm-%r@%h:%p -oControlPersist=60s",
	)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		// If context was cancelled or timed out, return the context error directly
		// so callers can use errors.Is(err, context.DeadlineExceeded) or
		// errors.Is(err, context.Canceled) to distinguish the cases.
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("git %s: %w (stderr: %s)", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

// HasHead returns true if the repo has at least one commit.
func HasHead(ctx context.Context, dir string) bool {
	_, err := run(ctx, dir, "rev-parse", "HEAD")
	return err == nil
}

// HasOrigin returns true if origin remote is configured.
func HasOrigin(ctx context.Context, dir string) bool {
	_, err := run(ctx, dir, "remote", "get-url", "origin")
	return err == nil
}

// HasUpstreamRemote returns true if a remote named "upstream" is configured.
func HasUpstreamRemote(ctx context.Context, dir string) bool {
	_, err := run(ctx, dir, "remote", "get-url", "upstream")
	return err == nil
}

// BranchTrackingRemote returns the name of the remote that the given branch
// is configured to track (e.g. "origin" or "upstream"), or "" if not set.
func BranchTrackingRemote(ctx context.Context, dir, branch string) string {
	out, err := run(ctx, dir, "config", "--get", "branch."+branch+".remote")
	if err != nil {
		return ""
	}
	return out
}

// CurrentBranch returns the current branch name, or "" if detached HEAD.
func CurrentBranch(ctx context.Context, dir string) string {
	out, err := run(ctx, dir, "symbolic-ref", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return out
}

// DefaultBranch detects the default branch using local refs only (no network).
// Tries: symbolic-ref refs/remotes/origin/HEAD, then probes origin/main, origin/master.
func DefaultBranch(ctx context.Context, dir string) string {
	out, err := run(ctx, dir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err == nil && out != "" {
		// Returns "origin/main" — strip prefix
		parts := strings.SplitN(out, "/", 2)
		if len(parts) == 2 {
			return parts[1]
		}
	}
	// Fallback: probe common names
	for _, candidate := range []string{"main", "master"} {
		_, err := run(ctx, dir, "show-ref", "--verify", "refs/remotes/origin/"+candidate)
		if err == nil {
			return candidate
		}
	}
	return ""
}

// RemoteDefaultBranch asks the remote for its CURRENT default branch via
// `git ls-remote --symref origin HEAD` and returns the short branch name
// (e.g. "main"). This is a NETWORK READ: it does not modify any local ref, so
// it is safe under --what-if and authoritative even when the locally-cached
// origin/HEAD has gone stale after a remote default-branch rename (where
// `git symbolic-ref refs/remotes/origin/HEAD` would still resolve to the dead
// old name). Returns "" with an error if the remote is unreachable or no
// HEAD symref is advertised.
//
// The first matching ls-remote line looks like: "ref: refs/heads/main\tHEAD".
func RemoteDefaultBranch(ctx context.Context, dir string) (string, error) {
	out, err := run(ctx, dir, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "ref: ") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "ref: "))
		if len(fields) == 0 {
			continue
		}
		return strings.TrimPrefix(fields[0], "refs/heads/"), nil
	}
	return "", fmt.Errorf("ls-remote advertised no HEAD symref for origin")
}

// HasUnmerged returns true if there are unmerged files (conflict in progress).
func HasUnmerged(ctx context.Context, dir string) bool {
	out, err := run(ctx, dir, "ls-files", "--unmerged")
	return err == nil && out != ""
}

// HasRebaseHead returns true if .git/REBASE_HEAD exists.
func HasRebaseHead(ctx context.Context, dir string) bool {
	gd, err := gitDir(ctx, dir)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(gd, "REBASE_HEAD"))
	return err == nil
}

// HasMergeHead returns true if .git/MERGE_HEAD exists.
func HasMergeHead(ctx context.Context, dir string) bool {
	gd, err := gitDir(ctx, dir)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(gd, "MERGE_HEAD"))
	return err == nil
}

// HasOtherOperationInProgress returns true if git is part-way through an
// operation that leaves HEAD detached on purpose: an interactive or merge-backend
// rebase between stops (rebase-merge/, rebase-apply/), a bisect, or a
// cherry-pick/revert sequence. REBASE_HEAD and MERGE_HEAD are checked separately
// by HasRebaseHead and HasMergeHead. Any error reading the git dir reports true,
// so callers treat an unreadable state as busy rather than idle.
func HasOtherOperationInProgress(ctx context.Context, dir string) bool {
	gd, err := gitDir(ctx, dir)
	if err != nil {
		return true
	}
	for _, name := range []string{"rebase-merge", "rebase-apply", "BISECT_LOG", "CHERRY_PICK_HEAD", "REVERT_HEAD", "sequencer"} {
		if _, err := os.Stat(filepath.Join(gd, name)); err == nil {
			return true
		}
	}
	return false
}

// HeadOnRemote returns true if HEAD is reachable from at least one local
// remote-tracking ref of the named remote (refs/remotes/<remote>/*). Local only,
// no network: it answers "has this commit already been published", not "is the
// remote still at it".
func HeadOnRemote(ctx context.Context, dir, remote string) bool {
	out, err := run(ctx, dir, "for-each-ref", "--contains", "HEAD", "--count=1",
		"--format=%(refname)", "refs/remotes/"+remote+"/")
	return err == nil && out != ""
}

// IsShallow returns true if the repo is a shallow clone.
func IsShallow(ctx context.Context, dir string) bool {
	out, _ := run(ctx, dir, "rev-parse", "--is-shallow-repository")
	return out == "true"
}

// HasSubmodules returns true if .gitmodules exists in the repo root.
func HasSubmodules(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".gitmodules"))
	return err == nil
}

// HasLocalChanges returns true if working tree or index is dirty.
func HasLocalChanges(ctx context.Context, dir string) bool {
	_, err1 := run(ctx, dir, "diff", "--quiet")
	_, err2 := run(ctx, dir, "diff", "--cached", "--quiet")
	return err1 != nil || err2 != nil
}

// RemoteTrackingRefExists returns true if refs/remotes/origin/<branch> exists locally.
func RemoteTrackingRefExists(ctx context.Context, dir, branch string) bool {
	_, err := run(ctx, dir, "show-ref", "--verify", "refs/remotes/origin/"+branch)
	return err == nil
}

// isTransientFetchError returns true for network errors that warrant a retry
// (dropped connections, partial transfers) as opposed to permanent failures
// (repo not found, auth denied, HTTP 4xx).
//
// Patterns are matched against the full lowercased error string returned by run(),
// which includes git's stderr. "rpc failed" alone is intentionally excluded — it
// matches HTTP 401/403 auth failures; specific sub-patterns (curl exit codes,
// pack-layer disconnects) are used instead.
func isTransientFetchError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	// Trailing-space discipline on curl exit codes ("curl 18 ", "curl 28 ")
	// avoids false positives on "curl 186" / "curl 280" etc.
	// curl 28 fires when http.lowSpeedTime triggers OR when the operation
	// times out at the curl layer; "operation timed out" covers the same
	// class without the curl-code prefix on some git versions.
	// gnutls_handshake / SSL_read cover TLS-layer flakes (macOS gnutls,
	// Linux openssl) that present as transient connection drops.
	return strings.Contains(msg, "curl 18 ") ||
		strings.Contains(msg, "curl 28 ") ||
		strings.Contains(msg, "operation timed out") ||
		strings.Contains(msg, "early eof") ||
		strings.Contains(msg, "unexpected disconnect while reading sideband") ||
		strings.Contains(msg, "invalid index-pack output") ||
		strings.Contains(msg, "gnutls_handshake") ||
		strings.Contains(msg, "ssl_read")
}

// FetchMaxAttempts is the maximum number of fetch attempts per ref.
// Exported so callers (state.go) can derive the total retry budget.
const FetchMaxAttempts = 3

// fetchRetryDelays holds the backoff base duration before each retry attempt
// (i.e. before attempt 1, before attempt 2, …). Length must equal
// FetchMaxAttempts-1; TestFetchRetryDelaysInvariant enforces this at test time.
// To add a fourth attempt: increment FetchMaxAttempts AND add a third entry here.
var fetchRetryDelays = []time.Duration{1 * time.Second, 3 * time.Second}

// fetchWithRetry calls fetch up to FetchMaxAttempts times, retrying on transient
// network errors (curl 18, early EOF, sideband disconnect, invalid index-pack
// output, curl 28, gnutls/ssl handshake failures). Backoff uses fetchRetryDelays
// + up-to-50% jitter; both sleeps are ctx-cancellable via time.NewTimer so no
// goroutine outlives the call.
//
// Each attempt receives a child context with the perAttempt timeout derived
// from parentCtx; the loop also exits when parentCtx itself expires (caller's
// total budget exhausted). Per-attempt context.DeadlineExceeded (with parent
// still alive) is treated as a transient timeout-class failure and retried.
//
// The global math/rand source is auto-seeded (Go ≥1.20, enforced by go.mod) so
// jitter is uncorrelated across parallel goroutines without explicit seeding.
func fetchWithRetry(parentCtx context.Context, perAttempt time.Duration, fetch func(context.Context) error) error {
	var lastErr error
	for attempt := 0; attempt < FetchMaxAttempts; attempt++ {
		if parentCtx.Err() != nil {
			return parentCtx.Err()
		}
		if attempt > 0 {
			// idx is always in-bounds: TestFetchRetryDelaysInvariant guarantees
			// len(fetchRetryDelays) == FetchMaxAttempts-1, and attempt-1 ranges
			// from 0 to FetchMaxAttempts-2 inclusive.
			base := fetchRetryDelays[attempt-1]
			// Jitter up to 50% of base to spread retries across parallel goroutines.
			// Guard against base ≤ 1ns (test fixtures) where int64(base)/2 == 0.
			jitter := time.Duration(0)
			if half := int64(base) / 2; half > 0 {
				jitter = time.Duration(rand.Int63n(half))
			}
			t := time.NewTimer(base + jitter)
			select {
			case <-t.C:
			case <-parentCtx.Done():
				// Stop() returns false when the timer already fired and put a value
				// in t.C's one-element buffer. Drain it now so the buffer is empty;
				// t is about to go out of scope, but the buffered value would otherwise
				// sit until GC — draining is the standard Go timer hygiene pattern.
				if !t.Stop() {
					<-t.C
				}
				return parentCtx.Err()
			}
		}
		attemptCtx, cancel := context.WithTimeout(parentCtx, perAttempt)
		err := fetch(attemptCtx)
		cancel()
		if err == nil {
			return nil
		}
		// Per-attempt budget elapsed while parent still alive — retry as transient.
		if errors.Is(err, context.DeadlineExceeded) && parentCtx.Err() == nil {
			lastErr = fmt.Errorf("attempt %d: per-attempt timeout after %s", attempt+1, perAttempt)
			continue
		}
		if !isTransientFetchError(err) {
			return err
		}
		lastErr = err
	}
	return fmt.Errorf("fetch failed after %d attempts: %w", FetchMaxAttempts, lastErr)
}

// FetchMultiRef attempts to fetch every ref in turn, retrying transient errors
// per fetchWithRetry. All refs share the parentCtx total budget. Returns nil
// if at least one ref succeeds (including partial success where cancellation
// interrupts later refs). Returns parentCtx.Err() when the context is
// cancelled before any ref has successfully landed.
func FetchMultiRef(parentCtx context.Context, perAttempt time.Duration, dir string, refs []string) error {
	// Fetch each candidate individually so a missing ref on the remote doesn't
	// prevent other candidates from being updated.
	anySucceeded := false
	var errs []error
	for _, ref := range refs {
		if err := parentCtx.Err(); err != nil {
			// Context cancelled before we could attempt this ref.
			if anySucceeded {
				// Some refs landed — caller can proceed with what's available.
				return nil
			}
			return err
		}
		// HTTP/1.1 downgrade is reserved for retry attempts only — happy-path
		// fetches use git's default HTTP/2 multiplexing. The closure-captured
		// `attempt` counter resets per ref.
		attempt := 0
		err := fetchWithRetry(parentCtx, perAttempt, func(ctx context.Context) error {
			forceHTTP1 := attempt > 0
			attempt++
			return runFetch(ctx, dir, ref, forceHTTP1)
		})
		if err == nil {
			anySucceeded = true
		} else {
			// A branch deleted on the remote leaves a stale refs/remotes/origin/<ref>
			// behind locally — plain `git fetch origin <ref>` errors on the missing
			// ref instead of updating/removing it (no implicit --prune). Left in
			// place, that stale ref still passes RemoteTrackingRefExists, so
			// DetectParent can pick a long-dead branch as the sync parent purely
			// because its commits-behind count (frozen at deletion time) happens to
			// be smaller than a live candidate's. Prune it here, the moment we have
			// positive proof from the remote that the branch is gone, so later
			// parent-detection never sees it. Best-effort: a failed prune must not
			// mask the real fetch error below.
			if isMissingRefError(err) {
				pruneStaleTrackingRef(dir, ref)
			}
			// Accumulate per-ref errors so the caller sees the full failure picture,
			// not just the last one. errors.Join preserves errors.Is traversal.
			errs = append(errs, fmt.Errorf("ref %s: %w", ref, err))
		}
	}
	if anySucceeded {
		return nil
	}
	// If the context was cancelled mid-loop (fetchWithRetry propagates ctx.Err()
	// directly), return that rather than a misleading domain error.
	if ctxErr := parentCtx.Err(); ctxErr != nil {
		return ctxErr
	}
	if len(errs) > 0 {
		return fmt.Errorf("all parent candidate refs unavailable: %w", errors.Join(errs...))
	}
	return fmt.Errorf("no parent candidate refs available")
}

// FetchSingleRef fetches a single ref from origin. HTTP/1.1 downgrade is
// reserved for retry attempts only — happy-path fetches use HTTP/2.
func FetchSingleRef(parentCtx context.Context, perAttempt time.Duration, dir, ref string) error {
	attempt := 0
	return fetchWithRetry(parentCtx, perAttempt, func(ctx context.Context) error {
		forceHTTP1 := attempt > 0
		attempt++
		return runFetch(ctx, dir, ref, forceHTTP1)
	})
}

// runFetch invokes `git fetch origin <ref>`, optionally downgrading to
// HTTP/1.1 via `-c http.version=HTTP/1.1` for retry attempts. Subprocess-only
// — no global git config mutation. HTTP/2 multiplexing failures (curl 18 /
// sideband disconnect) on flaky links correlate with the multiplexed transport,
// so downgrading on retry trades latency for reliability.
func runFetch(ctx context.Context, dir, ref string, forceHTTP1 bool) error {
	args := make([]string, 0, 5)
	if forceHTTP1 {
		args = append(args, "-c", "http.version=HTTP/1.1")
	}
	args = append(args, "fetch", "origin", ref)
	_, err := run(ctx, dir, args...)
	return err
}

// isMissingRefError returns true when a fetch/pull error indicates the
// requested ref does not exist on the remote ("couldn't find remote ref
// <name>") — the signature of a branch deleted upstream (e.g. a retired
// staging branch), as opposed to a transient network failure.
func isMissingRefError(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "couldn't find remote ref")
}

// pruneStaleTrackingRef deletes refs/remotes/origin/<branch> after the remote
// has confirmed the branch no longer exists. `git fetch origin <ref>` does
// not implicitly prune (no --prune flag here), so a deleted-upstream branch
// would otherwise leave its local tracking ref frozen at the last-fetched SHA
// forever. A frozen ref still satisfies RemoteTrackingRefExists, so without
// this prune, parent-branch detection (closest commits-behind across
// parentCandidates) can pick a long-dead branch purely because its stale
// distance happens to be smaller than a live candidate's.
// ref may be a full ref ("refs/heads/foo") or a short branch name ("foo");
// callers in this package only ever pass short names from parentCandidates.
// Best-effort: deletion failure is silently ignored, mirroring the
// already-non-fatal handling of the fetch error this is a side effect of.
func pruneStaleTrackingRef(dir, ref string) {
	branch := strings.TrimPrefix(ref, "refs/heads/")
	_, _ = run(context.Background(), dir, "update-ref", "-d", "refs/remotes/origin/"+branch)
}

// RevParse returns the SHA for a git ref. Returns "" if not found.
func RevParse(ctx context.Context, dir, ref string) string {
	out, err := run(ctx, dir, "rev-parse", ref)
	if err != nil {
		return ""
	}
	return out
}

// MergeBase returns the common ancestor SHA of HEAD and a remote ref. Returns "" if none.
func MergeBase(ctx context.Context, dir, remoteRef string) string {
	out, err := run(ctx, dir, "merge-base", "HEAD", remoteRef)
	if err != nil {
		return ""
	}
	return out
}

// CommitsBehind returns how many commits HEAD is behind a remote ref.
// Returns -1 if the command fails.
func CommitsBehind(ctx context.Context, dir, remoteRef string) int {
	out, err := run(ctx, dir, "rev-list", "--count", "HEAD.."+remoteRef)
	if err != nil {
		return -1
	}
	n := 0
	fmt.Sscanf(out, "%d", &n)
	return n
}

// DiffNameOnly returns the list of paths that differ between fromRef and
// toRef. Returns nil on any git error.
func DiffNameOnly(ctx context.Context, dir, fromRef, toRef string) []string {
	out, err := run(ctx, dir, "diff", "--name-only", fromRef, toRef)
	if err != nil || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// DiffEmptyPaths reports whether `git diff fromRef toRef -- paths...`
// produces zero output — i.e. fromRef and toRef are identical across exactly
// those paths (no full-tree comparison; paths outside the list may differ
// freely). Used to detect a feature branch whose own changes already exist,
// file-for-file, at the current remote tip under a different commit SHA
// (squash-merge, rebase-merge, or cherry-pick landed it upstream; the local
// branch/worktree is stale but `git merge-base --is-ancestor` can't see
// that — it only walks parent links, not tree content). An empty paths list
// returns false (nothing to compare, so no claim of identity is safe to
// make). Returns false (i.e. "assume NOT identical") on any git error so
// callers fail safe into the existing rebase/skip path.
func DiffEmptyPaths(ctx context.Context, dir, fromRef, toRef string, paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	args := append([]string{"diff", "--quiet", fromRef, toRef, "--"}, paths...)
	out, err := run(ctx, dir, args...)
	// `git diff --quiet` exits 0 when there is no difference, 1 when there is
	// a difference, and >1 on error. `run` only distinguishes err==nil from
	// err!=nil, so recover the exit code via exec.ExitError when non-nil.
	if err == nil {
		return true
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false
	}
	_ = out
	return false // ambiguous/error case: fail safe, let the normal path handle it
}

// ResetHard resets the current branch to ref, discarding all local changes.
func ResetHard(ctx context.Context, dir, ref string) error {
	_, err := run(ctx, dir, "reset", "--hard", ref)
	return err
}

// PullFFOnly runs git pull --ff-only for the given branch.
func PullFFOnly(ctx context.Context, dir, branch string) error {
	_, err := run(ctx, dir, "pull", "--ff-only", "origin", branch)
	return err
}

// Rebase runs git rebase against a remote ref.
func Rebase(ctx context.Context, dir, remoteRef string) error {
	_, err := run(ctx, dir, "rebase", remoteRef)
	return err
}

// RebaseAbort aborts an in-progress rebase. Uses context.Background() — must not
// be cancelled by the repo's deadline context.
func RebaseAbort(dir string) error {
	_, err := run(context.Background(), dir, "rebase", "--abort")
	return err
}

// ForceCleanRebaseState removes stale rebase state files when git rebase --abort
// refuses to run (e.g. REBASE_HEAD exists but rebase-merge/ is missing).
// ONLY call this after RebaseAbort has already returned "no rebase in progress"
// — that confirms the working tree is clean and the files are safe to remove.
func ForceCleanRebaseState(dir string) error {
	gd, err := gitDir(context.Background(), dir)
	if err != nil {
		return err
	}
	for _, f := range []string{"REBASE_HEAD"} {
		os.Remove(filepath.Join(gd, f)) // best-effort; ignore missing
	}
	for _, d := range []string{"rebase-merge", "rebase-apply"} {
		os.RemoveAll(filepath.Join(gd, d)) // best-effort; ignore missing
	}
	return nil
}

// MergeAbort aborts an in-progress merge. Uses context.Background() — must not
// be cancelled by the repo's deadline context.
func MergeAbort(dir string) error {
	_, err := run(context.Background(), dir, "merge", "--abort")
	return err
}

// ForceCleanMergeState removes a stale MERGE_HEAD when git merge --abort
// refuses to run. ONLY call after MergeAbort returned "no merge in progress".
func ForceCleanMergeState(dir string) error {
	gd, err := gitDir(context.Background(), dir)
	if err != nil {
		return err
	}
	for _, f := range []string{"MERGE_HEAD", "MERGE_MSG", "MERGE_MODE"} {
		os.Remove(filepath.Join(gd, f)) // best-effort; ignore missing
	}
	return nil
}

// StashPush creates an auto-stash with the given message.
func StashPush(ctx context.Context, dir, message string) error {
	_, err := run(ctx, dir, "stash", "push", "-m", message)
	return err
}

// StashPop pops the top stash entry.
func StashPop(ctx context.Context, dir string) error {
	_, err := run(ctx, dir, "stash", "pop")
	return err
}

// TopStashMessage returns the message of the top stash entry, or "" if none.
func TopStashMessage(ctx context.Context, dir string) string {
	out, err := run(ctx, dir, "stash", "list", "--max-count=1", "--pretty=%s")
	if err != nil {
		return ""
	}
	// Format is "stash@{0}: On <branch>: <message>" — extract after last ": "
	if idx := strings.LastIndex(out, ": "); idx >= 0 {
		return strings.TrimSpace(out[idx+2:])
	}
	return out
}

// CommonGitDir returns the absolute path of the repo's COMMON git directory
// (`git rev-parse --git-common-dir`, resolved to absolute). For an ordinary
// repo this is the same as its own .git dir. For a worktree checkout
// (`git worktree add`), this returns the MAIN checkout's .git dir -- the one
// thing every worktree of the same repo shares, since they all read/write
// the same refs/remotes/origin/* and object store even though each worktree
// has its own HEAD, index, and working files.
//
// Callers use this to detect when two discovered repo paths are actually
// worktrees of the same physical repo, so concurrent `git fetch` calls
// against them can be serialized: fetching into a shared remote-tracking ref
// from two processes at once races on git's ref-lock and fails intermittently
// ("cannot lock ref ... is at X but expected Y"). Returns "" on any error;
// callers must treat "" as "unknown / do not assume shared" rather than as a
// shared empty-string key across unrelated repos.
func CommonGitDir(ctx context.Context, dir string) string {
	out, err := run(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil || out == "" {
		return ""
	}
	if !filepath.IsAbs(out) {
		out = filepath.Join(dir, out)
	}
	resolved, err := filepath.EvalSymlinks(out)
	if err != nil {
		return out
	}
	return resolved
}

// LinkedWorktreeMain returns a linked checkout's primary worktree path.
// Empty means the primary checkout itself or unknown; callers must not remove it.
func LinkedWorktreeMain(ctx context.Context, dir string) string {
	out, err := run(ctx, dir, "worktree", "list", "--porcelain", "-z")
	if err != nil || !strings.HasPrefix(out, "worktree ") {
		return ""
	}
	primary := strings.TrimPrefix(strings.SplitN(out, "\x00", 2)[0], "worktree ")
	current, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	current, err = filepath.EvalSymlinks(current)
	if err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(primary)
	if err != nil || resolved == current {
		return ""
	}
	return primary
}

// gitDir returns the .git directory path for a repo (handles worktrees where .git is a file).
// ctx is used for the git subprocess in the worktree/submodule case so it can be cancelled.
func gitDir(ctx context.Context, dir string) (string, error) {
	// Fast path: .git as directory (no subprocess needed)
	gitPath := filepath.Join(dir, ".git")
	if info, err := os.Stat(gitPath); err == nil && info.IsDir() {
		return gitPath, nil
	}
	// Worktree/submodule: .git is a file pointing to real git dir
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--git-dir")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	gd := strings.TrimSpace(string(out))
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(dir, gd)
	}
	return gd, nil
}

// Run executes an arbitrary git command in dir and returns trimmed stdout.
// Used by the --prune-landed cleanup, which needs a handful of one-off
// commands (symbolic-ref, worktree remove, switch) that don't merit their
// own wrappers.
func Run(ctx context.Context, dir string, args ...string) (string, error) {
	return run(ctx, dir, args...)
}

// RunInput is Run with input fed to git on stdin (e.g. update-ref --stdin).
func RunInput(ctx context.Context, dir, input string, args ...string) (string, error) {
	return runInput(ctx, dir, input, args...)
}

// Worktree is one entry of `git worktree list --porcelain`.
type Worktree struct {
	Path     string
	Branch   string // full ref, e.g. refs/heads/feature/x; empty when detached or bare
	Detached bool
	Bare     bool
}

// Worktrees lists every worktree of the repository containing dir.
func Worktrees(ctx context.Context, dir string) ([]Worktree, error) {
	out, err := run(ctx, dir, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return nil, err
	}
	var list []Worktree
	var cur *Worktree
	for _, field := range strings.Split(out, "\x00") {
		switch {
		case strings.HasPrefix(field, "worktree "):
			list = append(list, Worktree{Path: strings.TrimPrefix(field, "worktree ")})
			cur = &list[len(list)-1]
		case cur == nil:
			continue
		case strings.HasPrefix(field, "branch "):
			cur.Branch = strings.TrimPrefix(field, "branch ")
		case field == "detached":
			cur.Detached = true
		case field == "bare":
			cur.Bare = true
		}
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("git worktree list returned no entries")
	}
	return list, nil
}

// SamePath reports whether a and b name the same directory after resolving
// symlinks. Any resolution error reports false.
func SamePath(a, b string) bool {
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		return false
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		return false
	}
	return ra == rb
}

// OperationInProgress reports whether the checkout at dir is part-way through
// a rebase, merge, bisect, cherry-pick or revert. A missing or unreadable
// checkout reports true, so callers treat it as busy.
func OperationInProgress(ctx context.Context, dir string) bool {
	if _, err := os.Stat(dir); err != nil {
		return true
	}
	return HasRebaseHead(ctx, dir) || HasMergeHead(ctx, dir) || HasOtherOperationInProgress(ctx, dir)
}
