package sync_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	syncp "gitsync/internal/sync"
)

// makeRepo creates a git repo with one commit and returns its path.
func makeRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustRun(t, dir, "git", "init", "--initial-branch=main")
	mustRun(t, dir, "git", "config", "user.email", "test@test.com")
	mustRun(t, dir, "git", "config", "user.name", "Test")
	mustRun(t, dir, "git", "commit", "--allow-empty", "-m", "init")
	return dir
}

// makeRepoWithRemote creates a repo wired to a local "remote" repo.
// Returns (local, remote) paths.
func makeRepoWithRemote(t *testing.T) (string, string) {
	t.Helper()
	remote := makeRepo(t)
	local := t.TempDir()
	mustRun(t, t.TempDir(), "git", "clone", remote, local)
	mustRun(t, local, "git", "config", "user.email", "test@test.com")
	mustRun(t, local, "git", "config", "user.name", "Test")
	return local, remote
}

func mustRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cmd %v: %v\n%s", args, err, out)
	}
}

func addCommit(t *testing.T, dir, msg string) {
	t.Helper()
	mustRun(t, dir, "git", "commit", "--allow-empty", "-m", msg)
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}

// makeRepoWithFile creates a local+remote pair where both have a tracked file.
func makeRepoWithFile(t *testing.T) (local, remote string) {
	t.Helper()
	remote = t.TempDir()
	mustRun(t, remote, "git", "init", "--initial-branch=main")
	mustRun(t, remote, "git", "config", "user.email", "test@test.com")
	mustRun(t, remote, "git", "config", "user.name", "Test")
	writeFile(t, remote, "tracked.txt", "initial")
	mustRun(t, remote, "git", "add", "tracked.txt")
	mustRun(t, remote, "git", "commit", "-m", "init with tracked file")
	local = t.TempDir()
	// git clone with absolute paths: cwd is irrelevant; use remote dir for stability.
	mustRun(t, remote, "git", "clone", remote, local)
	mustRun(t, local, "git", "config", "user.email", "test@test.com")
	mustRun(t, local, "git", "config", "user.name", "Test")
	return
}

func TestRun_UpToDate(t *testing.T) {
	local, _ := makeRepoWithRemote(t)
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusNoOp {
		t.Errorf("expected NoOp, got %v (skip: %s, fail: %s)", result.Status, result.SkipReason, result.FailReason)
	}
}

func TestRun_FastForward(t *testing.T) {
	local, remote := makeRepoWithRemote(t)
	// Add a commit to remote
	addCommit(t, remote, "remote commit")
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusUpdated {
		t.Errorf("expected Updated, got %v (skip: %s, fail: %s)", result.Status, result.SkipReason, result.FailReason)
	}
}

func TestRun_LocalAhead(t *testing.T) {
	local, _ := makeRepoWithRemote(t)
	addCommit(t, local, "local only commit")
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusNoOp {
		t.Errorf("expected NoOp (local ahead), got %v", result.Status)
	}
}

func TestRun_Diverged_Rebase(t *testing.T) {
	local, remote := makeRepoWithRemote(t)
	// Switch to a feature branch so Decide permits rebase (diverged default branch is always skipped)
	mustRun(t, local, "git", "checkout", "-b", "feature/test-branch")
	addCommit(t, remote, "remote commit")
	addCommit(t, local, "local commit")
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusRebased {
		t.Errorf("expected Rebased, got %v (skip: %s, fail: %s)", result.Status, result.SkipReason, result.FailReason)
	}
}

// TestRun_AlreadyLandedSquashMerge reproduces the 2026-10-02 incident end to
// end via the real Run() entry point: a feature branch's content gets
// squash-merged into the remote's default branch under a brand-new commit
// SHA (same content, no ancestry relationship), while the remote also
// advances with an unrelated commit. The feature checkout is diverged by SHA
// but fully subsumed by content — Run must report SkipAlreadyLanded with
// cleanup ManualSteps, not attempt a rebase or report a bare "pushed, use
// --force-rebase" skip.
func TestRun_AlreadyLandedSquashMerge(t *testing.T) {
	local, remote := makeRepoWithFile(t)
	mustRun(t, local, "git", "checkout", "-b", "feature/x")
	writeFile(t, local, "tracked.txt", "initial\nfeature change\n")
	mustRun(t, local, "git", "commit", "-am", "feature: add a line")

	// Remote advances independently, then lands the same content change
	// under its own new commit (squash-merge via MR simulation).
	addCommit(t, remote, "unrelated remote commit")
	writeFile(t, remote, "tracked.txt", "initial\nfeature change\n")
	mustRun(t, remote, "git", "commit", "-am", "feature: add a line (squashed)")

	// --verbose prints the full guarded script; a normal run prints a one-line hint.
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1, Verbose: true}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusSkipped || result.SkipReason != syncp.SkipAlreadyLanded {
		t.Fatalf("expected Skipped/SkipAlreadyLanded, got status=%v reason=%q (fail: %s)",
			result.Status, result.SkipReason, result.FailReason)
	}
	if len(result.ManualSteps) == 0 {
		t.Error("expected ManualSteps with cleanup guidance, got none")
	}
	foundDeleteStep := false
	for _, step := range result.ManualSteps {
		if strings.Contains(step, "'delete refs/heads/feature/x ") {
			foundDeleteStep = true
		}
	}
	if !foundDeleteStep {
		t.Errorf("expected a guarded deletion of feature/x, got: %v", result.ManualSteps)
	}

	// The same checkout, rerun with --prune-landed, cleans itself up.
	flags.Verbose, flags.PruneLanded = false, true
	result = syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusPruned {
		t.Fatalf("expected Pruned on rerun with --prune-landed, got %+v", result)
	}
}

func TestRun_NoRebase_Diverged(t *testing.T) {
	local, remote := makeRepoWithRemote(t)
	addCommit(t, remote, "remote commit")
	addCommit(t, local, "local commit")
	flags := syncp.Flags{NoRebase: true, FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusSkipped {
		t.Errorf("expected Skipped, got %v", result.Status)
	}
}

func TestRun_WhatIf(t *testing.T) {
	local, remote := makeRepoWithRemote(t)
	addCommit(t, remote, "remote commit")
	flags := syncp.Flags{WhatIf: true, FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})

	// --what-if for a fast-forwardable repo: status reflects what WOULD happen
	// (StatusUpdated) so the summary buckets are meaningful. SkipWhatIf is kept
	// as a backward-compat side-effect; the formatter now routes via WhatIfAction != "".
	if result.Status != syncp.StatusUpdated {
		t.Errorf("expected StatusUpdated for would-ff repo, got status=%v", result.Status)
	}
	if result.SkipReason != syncp.SkipWhatIf {
		t.Errorf("expected SkipWhatIf reason, got %q", result.SkipReason)
	}
	if result.WhatIfAction == "" {
		t.Error("expected WhatIfAction to be non-empty")
	}

	// Verify the ff actually didn't happen: a real run should still update.
	flags2 := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	result2 := syncp.Run(context.Background(), local, flags2, registry, syncp.DefaultSyncer{})
	if result2.Status != syncp.StatusUpdated {
		t.Errorf("after --what-if, real run should still update; got %v", result2.Status)
	}
}

// TestRun_DefaultBranchRenamed reproduces the master→main migration: a repo
// cloned while the remote default was "master", after the remote renamed its
// default to "main" and deleted "master". A targeted fetch of the (now stale)
// cached default branch fails with "couldn't find remote ref master". gitsync
// must recover by refreshing origin/HEAD, recognise the rename, and emit a
// SkipDefaultRenamed result with copy-pasteable remediation steps — NOT a hard
// fetch failure.
func TestRun_DefaultBranchRenamed(t *testing.T) {
	remote := t.TempDir()
	mustRun(t, remote, "git", "init", "--initial-branch=master")
	mustRun(t, remote, "git", "config", "user.email", "test@test.com")
	mustRun(t, remote, "git", "config", "user.name", "Test")
	mustRun(t, remote, "git", "commit", "--allow-empty", "-m", "init")

	local := t.TempDir()
	mustRun(t, remote, "git", "clone", remote, local)
	mustRun(t, local, "git", "config", "user.email", "test@test.com")
	mustRun(t, local, "git", "config", "user.name", "Test")

	// Simulate the remote renaming its default branch master→main. On a non-bare
	// remote checked out on master, this also moves HEAD to main and removes the
	// old refs/heads/master, so the local clone's `git fetch origin master` 404s.
	mustRun(t, remote, "git", "branch", "-m", "master", "main")

	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})

	if result.Status != syncp.StatusSkipped || result.SkipReason != syncp.SkipDefaultRenamed {
		t.Fatalf("expected Skipped/SkipDefaultRenamed, got status=%v skip=%q fail=%q",
			result.Status, result.SkipReason, result.FailReason)
	}
	// Assert the FULL ordered remediation sequence: order is load-bearing
	// (prune must precede branch -u origin/main; upstream must be set before the
	// ff merge). A dropped or reordered step would otherwise pass silently.
	wantSteps := []string{
		"cd '" + local + "'",
		"git fetch origin --prune",
		"git branch -m master main",
		"git branch -u origin/main main",
		"git merge --ff-only origin/main",
		"git remote set-head origin -a",
	}
	if len(result.ManualSteps) != len(wantSteps) {
		t.Fatalf("ManualSteps length = %d, want %d; got: %v", len(result.ManualSteps), len(wantSteps), result.ManualSteps)
	}
	for i, want := range wantSteps {
		if result.ManualSteps[i] != want {
			t.Errorf("ManualSteps[%d] = %q, want %q", i, result.ManualSteps[i], want)
		}
	}
}

// TestRun_DefaultBranchRenamed_WhatIf pins the dry-run contract: detecting a
// default-branch rename must be READ-ONLY. The recovery queries the remote with
// ls-remote (no local writes) rather than fetch --prune / set-head, so a
// --what-if run must leave origin/HEAD and the stale origin/master tracking ref
// byte-identical while still surfacing the SkipDefaultRenamed preview.
func TestRun_DefaultBranchRenamed_WhatIf(t *testing.T) {
	remote := t.TempDir()
	mustRun(t, remote, "git", "init", "--initial-branch=master")
	mustRun(t, remote, "git", "config", "user.email", "test@test.com")
	mustRun(t, remote, "git", "config", "user.name", "Test")
	mustRun(t, remote, "git", "commit", "--allow-empty", "-m", "init")

	local := t.TempDir()
	mustRun(t, remote, "git", "clone", remote, local)
	mustRun(t, local, "git", "config", "user.email", "test@test.com")
	mustRun(t, local, "git", "config", "user.name", "Test")
	mustRun(t, remote, "git", "branch", "-m", "master", "main")

	before := refState(t, local)
	flags := syncp.Flags{WhatIf: true, FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	after := refState(t, local)

	if result.Status != syncp.StatusSkipped || result.SkipReason != syncp.SkipDefaultRenamed {
		t.Fatalf("expected Skipped/SkipDefaultRenamed preview, got status=%v skip=%q", result.Status, result.SkipReason)
	}
	if before != after {
		t.Errorf("--what-if mutated local refs:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	// The dry-run preview must carry the SAME remediation steps as a real run —
	// otherwise --what-if understates what the user will see.
	if len(result.ManualSteps) != 6 {
		t.Errorf("--what-if dropped remediation steps: got %d, want 6: %v", len(result.ManualSteps), result.ManualSteps)
	}
}

// refState captures all remote-tracking refs plus the origin/HEAD symref target
// so a test can assert a run left them unchanged.
func refState(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("git", "for-each-ref", "refs/remotes/origin")
	cmd.Dir = dir
	refs, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("for-each-ref: %v\n%s", err, refs)
	}
	// symbolic-ref may legitimately fail (dangling HEAD); capture either way.
	head := exec.Command("git", "symbolic-ref", "refs/remotes/origin/HEAD")
	head.Dir = dir
	headOut, _ := head.CombinedOutput()
	return string(refs) + "|HEAD=" + string(headOut)
}

func TestRun_EmptyRepo(t *testing.T) {
	dir := t.TempDir()
	mustRun(t, dir, "git", "init")
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), dir, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusSkipped || result.SkipReason != syncp.SkipEmptyRepo {
		t.Errorf("expected SkipEmptyRepo, got %v / %v", result.Status, result.SkipReason)
	}
}

func TestRun_FetchTimeout(t *testing.T) {
	local, _ := makeRepoWithRemote(t)
	// FetchTimeout=0 → context.WithTimeout(ctx, 0*time.Second) creates a context whose
	// deadline is already in the past. Go's context.WithDeadline calls cancel() synchronously
	// when the deadline has passed, so fetchCtx.Err() == context.DeadlineExceeded immediately.
	// FetchMultiRef checks ctx.Err() before spawning any subprocess, so this is deterministic.
	// NOTE: do not lower go.mod below go 1.20 without re-evaluating this test.
	flags := syncp.Flags{FetchTimeout: 0, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusSkipped || result.SkipReason != syncp.SkipFetchTimeout {
		t.Errorf("expected SkipFetchTimeout, got status=%v reason=%q", result.Status, result.SkipReason)
	}
}

func TestRun_FastForward_DirtyWorktree(t *testing.T) {
	local, remote := makeRepoWithFile(t)
	// Remote adds a new file (no conflict with local dirty state)
	writeFile(t, remote, "other.txt", "from-remote")
	mustRun(t, remote, "git", "add", "other.txt")
	addCommit(t, remote, "remote adds other file")
	// Dirty the local tracked.txt (unstaged)
	writeFile(t, local, "tracked.txt", "dirty-local")

	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusUpdated {
		t.Errorf("expected Updated (FF with stash), got %v (skip=%s fail=%s)", result.Status, result.SkipReason, result.FailReason)
	}
	// tracked.txt should be restored to local dirty content after stash pop
	content, err := os.ReadFile(filepath.Join(local, "tracked.txt"))
	if err != nil {
		t.Fatalf("tracked.txt missing after stash pop: %v", err)
	}
	if string(content) != "dirty-local" {
		t.Errorf("tracked.txt = %q after stash pop, want %q", string(content), "dirty-local")
	}
	// Registry must be empty — no orphaned stash entries
	if entries := registry.List(); len(entries) != 0 {
		t.Errorf("registry has %d orphaned entries after successful FF+stash", len(entries))
	}
}

func TestRun_Rebase_DirtyWorktree(t *testing.T) {
	local, remote := makeRepoWithFile(t)
	mustRun(t, local, "git", "checkout", "-b", "feature/stash-test")
	// Diverge: remote and local each add a distinct commit
	writeFile(t, remote, "remote-change.txt", "from-remote")
	mustRun(t, remote, "git", "add", "remote-change.txt")
	addCommit(t, remote, "remote commit")
	writeFile(t, local, "local-change.txt", "from-local")
	mustRun(t, local, "git", "add", "local-change.txt")
	addCommit(t, local, "local commit")
	// Dirty the local tracked.txt (unstaged)
	writeFile(t, local, "tracked.txt", "dirty-local")

	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusRebased {
		t.Errorf("expected Rebased (rebase with stash), got %v (skip=%s fail=%s)", result.Status, result.SkipReason, result.FailReason)
	}
	// tracked.txt should be restored to local dirty content after stash pop
	content, err := os.ReadFile(filepath.Join(local, "tracked.txt"))
	if err != nil {
		t.Fatalf("tracked.txt missing after stash pop: %v", err)
	}
	if string(content) != "dirty-local" {
		t.Errorf("tracked.txt = %q after stash pop, want %q", string(content), "dirty-local")
	}
	// Registry must be empty
	if entries := registry.List(); len(entries) != 0 {
		t.Errorf("registry has %d orphaned entries after successful rebase+stash", len(entries))
	}
}

// TestRun_RebaseInProgress_AutoAbort verifies that an in-progress rebase (REBASE_HEAD
// present from a previous interrupted run) is automatically aborted and the repo is
// then synced normally — rather than being skipped with SkipRebaseInProgress.
func TestRun_RebaseInProgress_AutoAbort(t *testing.T) {
	local, remote := makeRepoWithFile(t)

	// Remote gets a new commit (local will be behind — fast-forward candidate).
	writeFile(t, remote, "tracked.txt", "remote-v2")
	mustRun(t, remote, "git", "add", "tracked.txt")
	addCommit(t, remote, "remote update")

	// Simulate an interrupted rebase by creating a conflicting rebase state.
	// Start a diverging local commit so we can force a real rebase-in-progress.
	writeFile(t, local, "other.txt", "local-only")
	mustRun(t, local, "git", "add", "other.txt")
	addCommit(t, local, "local diverging commit")

	// Fetch so git knows about origin/main, then start a conflicting rebase.
	mustRun(t, local, "git", "fetch", "origin")

	// Force a rebase conflict: both sides modify tracked.txt differently.
	writeFile(t, remote, "tracked.txt", "conflict-remote")
	mustRun(t, remote, "git", "add", "tracked.txt")
	addCommit(t, remote, "remote conflict commit")
	mustRun(t, local, "git", "fetch", "origin")
	writeFile(t, local, "tracked.txt", "conflict-local")
	mustRun(t, local, "git", "add", "tracked.txt")
	addCommit(t, local, "local conflict commit")

	// Start a rebase that will conflict — leaves REBASE_HEAD behind.
	cmd := exec.Command("git", "rebase", "origin/main")
	cmd.Dir = local
	_ = cmd.Run() // expected to fail (conflict); we only care that REBASE_HEAD exists

	// Verify the precondition: REBASE_HEAD must exist.
	gitDir := filepath.Join(local, ".git")
	if _, err := os.Stat(filepath.Join(gitDir, "REBASE_HEAD")); err != nil {
		t.Skip("rebase did not leave REBASE_HEAD — git version may handle this differently")
	}

	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})

	// Must NOT be skipped due to rebase-in-progress — the auto-abort should have cleared it.
	if result.Status == syncp.StatusSkipped && result.SkipReason == syncp.SkipRebaseInProgress {
		t.Errorf("Run should auto-abort stale rebase; got SkipRebaseInProgress instead")
	}
}

func TestRun_FastForward_StashConflict(t *testing.T) {
	local, remote := makeRepoWithFile(t)
	// Remote modifies the SAME file that local has dirty — stash pop will conflict.
	writeFile(t, remote, "tracked.txt", "from-remote")
	mustRun(t, remote, "git", "add", "tracked.txt")
	addCommit(t, remote, "remote modifies tracked.txt")
	writeFile(t, local, "tracked.txt", "dirty-local")

	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, syncp.DefaultSyncer{})
	if result.Status != syncp.StatusStashConflict {
		t.Errorf("expected StatusStashConflict, got %v (skip=%s fail=%s)", result.Status, result.SkipReason, result.FailReason)
	}
	// Registry entry MUST remain — stash was not popped, interrupt handler can retry.
	if entries := registry.List(); len(entries) != 1 {
		t.Errorf("registry should have 1 orphaned entry after stash conflict, got %d", len(entries))
	}
}

// ---------------------------------------------------------------------------
// Spy syncer — verifies that Execute routes through the RepoSyncer interface
// ---------------------------------------------------------------------------

// spySyncer wraps DefaultSyncer, records every call, and lets tests inject
// controlled errors for the Rebase and RebaseAbort paths.
type spySyncer struct {
	syncp.DefaultSyncer
	rebaseErr error
	abortErr  error
	calls     []string
}

func (s *spySyncer) Rebase(ctx context.Context, state syncp.RepoState, flags syncp.Flags) error {
	s.calls = append(s.calls, "Rebase")
	if s.rebaseErr != nil {
		return s.rebaseErr
	}
	return s.DefaultSyncer.Rebase(ctx, state, flags)
}

func (s *spySyncer) RebaseAbort(state syncp.RepoState) error {
	s.calls = append(s.calls, "RebaseAbort")
	// Don't delegate to DefaultSyncer.RebaseAbort when abortErr is nil: no
	// real git rebase was started by the spy, so git rebase --abort would fail.
	return s.abortErr
}

// TestExecute_RebaseConflict verifies that when Rebase returns an error and
// RebaseAbort succeeds, Execute reports StatusRebaseConflict.
func TestExecute_RebaseConflict(t *testing.T) {
	local, remote := makeRepoWithRemote(t)
	// Feature branch so Decide permits rebase (diverged default branch is always skipped).
	mustRun(t, local, "git", "checkout", "-b", "feature/spy-rebase")
	addCommit(t, remote, "remote commit")
	addCommit(t, local, "local commit")

	spy := &spySyncer{rebaseErr: fmt.Errorf("simulated rebase conflict")}
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, spy)

	if result.Status != syncp.StatusRebaseConflict {
		t.Errorf("expected StatusRebaseConflict, got %v (skip=%s fail=%s)", result.Status, result.SkipReason, result.FailReason)
	}
	if !containsCall(spy.calls, "Rebase") {
		t.Errorf("expected Rebase to be called; calls=%v", spy.calls)
	}
	if !containsCall(spy.calls, "RebaseAbort") {
		t.Errorf("expected RebaseAbort to be called after rebase failure; calls=%v", spy.calls)
	}
}

// TestExecute_ManualIntervention verifies that when both Rebase and
// RebaseAbort fail, Execute reports StatusManualInterventionRequired.
func TestExecute_ManualIntervention(t *testing.T) {
	local, remote := makeRepoWithRemote(t)
	mustRun(t, local, "git", "checkout", "-b", "feature/spy-manual")
	addCommit(t, remote, "remote commit")
	addCommit(t, local, "local commit")

	spy := &spySyncer{
		rebaseErr: fmt.Errorf("simulated rebase conflict"),
		abortErr:  fmt.Errorf("simulated abort failure"),
	}
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	registry := &syncp.StashRegistry{}
	result := syncp.Run(context.Background(), local, flags, registry, spy)

	if result.Status != syncp.StatusManualInterventionRequired {
		t.Errorf("expected StatusManualInterventionRequired, got %v (skip=%s fail=%s)", result.Status, result.SkipReason, result.FailReason)
	}
}

func containsCall(calls []string, target string) bool {
	for _, c := range calls {
		if c == target {
			return true
		}
	}
	return false
}

// TestExecute_BasePreservesFetchKind verifies that FetchKind and
// FetchLastError flow from RepoState into RepoResult via the base struct
// in Execute.
func TestExecute_BasePreservesFetchKind(t *testing.T) {
	state := syncp.RepoState{
		RepoPath:       "/x",
		FetchKind:      syncp.FetchKindTransientGaveUp,
		FetchLastError: "curl 18 transfer closed",
	}
	action := syncp.Action{Type: syncp.ActionSkip, SkipReason: syncp.SkipFetchTimeout}
	r := syncp.Execute(context.Background(), state, action, syncp.Flags{}, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
	if r.FetchKind != syncp.FetchKindTransientGaveUp {
		t.Errorf("FetchKind = %v, want FetchKindTransientGaveUp", r.FetchKind)
	}
	if r.FetchLastError != "curl 18 transfer closed" {
		t.Errorf("FetchLastError lost: %q", r.FetchLastError)
	}
}

// TestExecute_BasePreservesFetchKindOK covers the success path — without it
// only the failure-path FetchKind values are exercised.
func TestExecute_BasePreservesFetchKindOK(t *testing.T) {
	state := syncp.RepoState{
		RepoPath:  "/x",
		FetchKind: syncp.FetchKindOK,
	}
	action := syncp.Action{Type: syncp.ActionNoOp}
	r := syncp.Execute(context.Background(), state, action, syncp.Flags{}, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
	if r.FetchKind != syncp.FetchKindOK {
		t.Errorf("FetchKind = %v, want FetchKindOK (success path must propagate)", r.FetchKind)
	}
	if r.FetchLastError != "" {
		t.Errorf("FetchLastError = %q, want empty on success", r.FetchLastError)
	}
}
