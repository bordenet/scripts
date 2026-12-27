package sync

import (
	"sort"
	gosync "sync"

	inttypes "gitsync/internal/types"
)

// Status represents the outcome of processing a single repo.
type Status int

const (
	StatusUpdated                    Status = iota // fast-forward succeeded
	StatusRebased                                  // rebase succeeded
	StatusReset                                    // git reset --hard to origin (unrelated history)
	StatusNoOp                                     // already up to date or local ahead
	StatusSkipped                                  // deliberate skip (see SkipReason)
	StatusFailed                                   // unrecoverable error
	StatusRebaseConflict                           // rebase attempted, conflict, rolled back
	StatusStashConflict                            // stash pop conflicted after successful op
	StatusManualInterventionRequired               // git state corrupt, human must fix
	StatusPruned                                   // already-landed branch (and linked worktree) removed by --prune-landed
)

// SkipReason describes why a repo was skipped.
type SkipReason string

const (
	SkipEmptyRepo          SkipReason = "empty repo (no commits)"
	SkipNoRemote           SkipReason = "no origin remote"
	SkipDetachedHEAD       SkipReason = "detached HEAD"
	SkipUnresolvedConflict SkipReason = "unresolved conflicts"
	SkipRebaseInProgress   SkipReason = "rebase in progress (REBASE_HEAD present)"
	SkipMergeInProgress    SkipReason = "merge in progress (MERGE_HEAD present)"
	SkipFetchTimeout       SkipReason = "fetch timed out"
	SkipCancelled          SkipReason = "cancelled by signal"
	SkipNoCommonAncestor   SkipReason = "no common ancestor with parent branch"
	SkipNoRemoteTracking   SkipReason = "remote tracking ref missing after fetch"
	SkipAmbiguousBranch    SkipReason = "ambiguous branch pattern"
	SkipDivergedNoRebase   SkipReason = "diverged (use default behavior to rebase)"
	SkipPushedNeedForce    SkipReason = "branch pushed to origin; use --force-rebase"
	SkipShallowClone       SkipReason = "shallow clone, rebase unsafe"
	SkipHasSubmodules      SkipReason = "submodules present, rebase unsafe"
	SkipNoStash            SkipReason = "local changes present and --no-stash set"
	SkipWhatIf             SkipReason = "dry run (--what-if)"
	SkipDefaultDiverged    SkipReason = "default branch diverged (manual intervention needed)"
	SkipRemoteGone         SkipReason = "remote repository no longer exists"
	SkipUntrackedConflict  SkipReason = "untracked files would be overwritten by pull"
	SkipUpstreamFeature    SkipReason = "feature branch tracks upstream -- MR workflow"
	SkipDefaultRenamed     SkipReason = "remote renamed its default branch; local branch is stale"
	SkipRecentFetch        SkipReason = "fetched recently (--skip-recent)"
	SkipAlreadyLanded      SkipReason = "already landed upstream under a different SHA; branch/worktree is stale"
)

// ActionType is the category of action Decide returns.
type ActionType int

const (
	ActionNoOp ActionType = iota
	ActionFastForward
	ActionRebase
	ActionResetHard // git reset --hard origin/<parent> for unrelated-history default branches
	ActionSkip
	ActionFail
)

// Action is the output of Decide — what should happen for this repo.
type Action struct {
	Type                  ActionType
	SkipReason            SkipReason
	FailReason            string
	ForceRebase           bool // true when rebasing a pushed branch (--force-rebase)
	WhatIf                bool // true when --what-if flag is set
	RequiresCleanWorktree bool // true for FastForward and Rebase; false for all others
}

// BranchType classifies a branch relative to the repo's default branch.
// Re-exported from internal/types to avoid import cycles; internal/branch uses internal/types directly.
type BranchType = inttypes.BranchType

const (
	BranchTypeDefault   = inttypes.BranchTypeDefault
	BranchTypeFeature   = inttypes.BranchTypeFeature
	BranchTypeAmbiguous = inttypes.BranchTypeAmbiguous
)

// RepoState holds all observed facts about a repo — populated before Decide is called.
// Guard order in Decide is load-bearing and must match the order fields are populated
// in CollectState.
type RepoState struct {
	RepoPath      string
	IsEmpty       bool   // true if no HEAD (git rev-parse HEAD fails)
	CurrentBranch string // "" if detached HEAD
	DefaultBranch string // detected via git symbolic-ref (local, no network)
	ParentBranch  string // for feature branches; set by DetectParent
	// RenamedDefaultFrom/To are set by CollectState when a targeted fetch of the
	// default branch 404s ("couldn't find remote ref") and a network refresh of
	// origin/HEAD reveals the remote renamed its default branch (e.g. master→main)
	// while the local branch still carries the old name. Decide routes these to
	// SkipDefaultRenamed; Execute renders rename remediation steps from them.
	RenamedDefaultFrom string
	RenamedDefaultTo   string
	BranchType         BranchType
	LocalSHA           string
	RemoteSHA          string // origin/<parent> AFTER fetch; "" if not found
	BaseSHA            string // merge-base HEAD origin/<parent>; "" if no common ancestor
	HasLocalChanges    bool
	// DetachedAtPublished is true only for a detached HEAD that is safe to leave
	// alone: no tracked changes, no conflict or in-progress rebase, merge,
	// bisect, cherry-pick or revert, and HEAD already reachable from an origin
	// remote-tracking ref. Typical case: a throwaway release or review worktree
	// checked out at a tested commit. Decide reports it as a no-op rather than
	// a skip, because nothing there can be synced or lost.
	DetachedAtPublished bool
	HasUnmerged         bool // true if git ls-files --unmerged has output
	HasRebaseHead       bool // true if .git/REBASE_HEAD exists
	HasMergeHead        bool // true if .git/MERGE_HEAD exists
	IsShallow           bool
	HasSubmodules       bool // .gitmodules file exists in repo root
	IsPushed            bool // refs/remotes/origin/<CurrentBranch> exists locally (Feature only)
	// SubsumedByRemote is true when a Feature branch's own changes (the diff
	// between BaseSHA and LocalSHA) already exist, file-for-file, in RemoteSHA.
	// This catches squash-merged/rebase-merged branches: the MR landed under a
	// brand-new commit SHA, so `merge-base --is-ancestor` can't see it, but the
	// content is already upstream and the branch is stale, not diverged.
	// Computed lazily (only once Decide would otherwise classify the branch as
	// diverged) since it costs an extra `git diff` call. Feature branches only.
	SubsumedByRemote   bool
	LinkedWorktreeMain string // primary checkout for a linked worktree; empty for main or unknown
	HasOrigin          bool
	HasUpstream        bool   // true if a remote named "upstream" is configured
	TrackingRemote     string // the remote that CurrentBranch is configured to track ("origin", "upstream", etc.)
	// FetchErr is set only when FetchKind == FetchKindTransientGaveUp — it
	// carries the wrapped git error so decide.go can surface it as FailReason.
	FetchErr error
	// FetchKind classifies the fetch outcome; decide.go switches on it
	// to route Skip / Fail / continue.
	FetchKind      FetchKind
	FetchLastError string // truncated remote error string for remediation hints
}

// FetchKind classifies the outcome of the fetch step. decide.go switches
// on this enum directly; no parallel bool encoding.
//
// Cancellation MUST be checked before timeout in the classifier — SIGINT
// from main.go propagates as context.Canceled and must NOT be conflated
// with a network timeout.
type FetchKind int

const (
	FetchKindOK              FetchKind = iota
	FetchKindTimeout                   // parent ctx OR fetch ctx DeadlineExceeded
	FetchKindCancelled                 // ctx.Canceled (SIGINT propagation) — distinct from Timeout
	FetchKindTransientGaveUp           // FetchMaxAttempts exhausted on curl 18 / EOF / etc.
	FetchKindRepoGone                  // repository not found / does not exist
)

func (k FetchKind) String() string {
	switch k {
	case FetchKindOK:
		return "ok"
	case FetchKindTimeout:
		return "timeout"
	case FetchKindCancelled:
		return "cancelled"
	case FetchKindTransientGaveUp:
		return "transient-gave-up"
	case FetchKindRepoGone:
		return "repo-gone"
	default:
		return "unknown"
	}
}

// RepoResult is sent on the results channel after a repo is processed.
type RepoResult struct {
	RepoPath      string
	DisplayName   string // relative path for output (set by main after discovery)
	Status        Status
	SkipReason    SkipReason
	SkipDetail    string // optional extra context appended to SkipReason in output (e.g. "12s ago")
	FailReason    string
	CurrentBranch string
	ParentBranch  string
	BranchType    BranchType
	ForceRebase   bool   // triggers force-push warning in summary
	WhatIfAction  string // non-empty when --what-if
	ElapsedMs     int64
	ManualSteps   []string // actionable recovery instructions
	// DetachedAtPublished mirrors RepoState.DetachedAtPublished so the
	// formatter can say why a detached HEAD counts as a no-op.
	DetachedAtPublished bool
	// FetchKind / FetchLastError are propagated from RepoState by Execute()
	// so the formatter can render per-kind remediation hints.
	FetchKind      FetchKind
	FetchLastError string
}

// Flags holds all parsed CLI flags.
type Flags struct {
	NoRebase      bool
	NoStash       bool
	ForceRebase   bool
	WhatIf        bool
	Concurrency   int
	FetchTimeout  int  // seconds
	RebaseTimeout int  // seconds
	SkipRecent    int  // seconds; 0 = disabled
	PruneLanded   bool // remove already-landed (squash-merged) branches and their linked worktrees
	Verbose       bool
	All           bool
}

// IsNoteworthyResult reports whether r should be surfaced inline during a compact
// (non-verbose) run. It is used by the run-loop in main.go; ShowSummary has its
// own independent branching.
//
// Rules:
//   - WhatIf results (r.WhatIfAction != "") are always shown — the dry-run preview
//     is the whole point of --what-if. Note: synthetic results injected outside the
//     normal execute path (e.g. the self-update result in main.go) do not carry
//     WhatIfAction; callers must gate on flags.WhatIf separately for those.
//   - Clean real outcomes (Updated, Rebased without force-push, Reset, NoOp)
//     are suppressed; the rolling progress line and summary count them.
//   - ForceRebase rebases surface the actionable ⚠ force-push warning.
//   - SkipCancelled skips are suppressed inline (SIGINT flood prevention);
//     they still appear in the summary's Skipped group.
//   - Everything else (other Skipped reasons, Failed, conflicts) is shown.
func IsNoteworthyResult(r RepoResult) bool {
	// WhatIf dry-run results must always be shown so the user can see the preview.
	// We check WhatIfAction (set by execute.go for every WhatIf result) rather than
	// SkipReason so that non-Skipped statuses (Updated, Rebased, …) are handled
	// without overloading the skip-reason field with mode semantics.
	if r.WhatIfAction != "" {
		return true
	}
	switch r.Status {
	case StatusUpdated, StatusReset, StatusNoOp:
		// Clean outcomes: suppress in compact mode.
		return false
	case StatusRebased:
		// Clean rebase is silent; force-push warning must surface.
		return r.ForceRebase
	case StatusSkipped:
		// Cancellation and recent-fetch skips are informational — not surfaced inline.
		return r.SkipReason != SkipCancelled && r.SkipReason != SkipRecentFetch
	}
	return true
}

// StashEntry records a single active auto-stash.
type StashEntry struct {
	RepoPath     string
	StashMessage string // used to confirm identity before popping
}

// StashRegistry is a goroutine-safe registry of repos with active auto-stashes.
type StashRegistry struct {
	mu      gosync.Mutex
	entries map[string]StashEntry
}

// Add records that repoPath has an active stash with the given message.
func (r *StashRegistry) Add(entry StashEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.entries == nil {
		r.entries = make(map[string]StashEntry)
	}
	r.entries[entry.RepoPath] = entry
}

// Remove deletes the stash record for repoPath.
func (r *StashRegistry) Remove(repoPath string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, repoPath)
}

// List returns a sorted copy of all active stash entries.
func (r *StashRegistry) List() []StashEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]StashEntry, 0, len(r.entries))
	for _, e := range r.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RepoPath < out[j].RepoPath })
	return out
}
