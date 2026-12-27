package sync_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	syncp "gitsync/internal/sync"
)

func landedFlags(prune bool) syncp.Flags {
	return syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1, PruneLanded: prune}
}

func runLanded(t *testing.T, dir string, flags syncp.Flags) syncp.RepoResult {
	t.Helper()
	return syncp.Run(context.Background(), dir, flags, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
}

func branchExists(local, branch string) bool {
	cmd := exec.Command("git", "show-ref", "--verify", "--quiet", "refs/heads/"+branch)
	cmd.Dir = local
	return cmd.Run() == nil
}

func requireNotPruned(t *testing.T, r syncp.RepoResult, local, checkout, wantReason string) {
	t.Helper()
	if r.Status != syncp.StatusSkipped || r.SkipReason != syncp.SkipAlreadyLanded {
		t.Fatalf("expected already-landed skip, got %+v", r)
	}
	if len(r.ManualSteps) == 0 || !strings.Contains(r.ManualSteps[0], wantReason) {
		t.Fatalf("expected refusal mentioning %q, got %q", wantReason, r.ManualSteps)
	}
	if !branchExists(local, "feature/x") {
		t.Fatal("refused prune still deleted the branch")
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatalf("refused prune removed the checkout: %v", err)
	}
}

// A normal run names the flag in one line instead of dumping the script.
func TestAlreadyLandedDefaultOutputIsOneLineHint(t *testing.T) {
	_, _, checkout := makeLandedCleanupRepo(t, true)
	r := runLanded(t, checkout, landedFlags(false))
	if r.SkipReason != syncp.SkipAlreadyLanded {
		t.Fatalf("expected already-landed skip, got %+v", r)
	}
	if len(r.ManualSteps) != 1 || !strings.Contains(r.ManualSteps[0], "--prune-landed") {
		t.Fatalf("expected a one-line --prune-landed hint, got %q", r.ManualSteps)
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Fatal("a run without --prune-landed must not change anything")
	}
}

func TestPruneLandedRemovesStaleBranch(t *testing.T) {
	for _, linked := range []bool{false, true} {
		name := "main-checkout"
		if linked {
			name = "linked-worktree"
		}
		t.Run(name, func(t *testing.T) {
			local, _, checkout := makeLandedCleanupRepo(t, linked)
			// A clean, idle detached worktree elsewhere must not block cleanup.
			mustRun(t, local, "git", "worktree", "add", "--detach", filepath.Join(t.TempDir(), "review"), "main")

			r := runLanded(t, checkout, landedFlags(true))
			if r.Status != syncp.StatusPruned {
				t.Fatalf("expected pruned, got %+v", r)
			}
			if branchExists(local, "feature/x") {
				t.Fatal("stale branch still exists")
			}
			if linked {
				if _, err := os.Stat(checkout); !os.IsNotExist(err) {
					t.Fatalf("linked worktree still exists: %v", err)
				}
			} else {
				if gitOutput(t, local, "rev-parse", "HEAD") != gitOutput(t, local, "rev-parse", "origin/main") {
					t.Fatal("main checkout not on origin/main after prune")
				}
				if gitOutput(t, local, "symbolic-ref", "HEAD") != "refs/heads/main" {
					t.Fatal("main checkout not switched to main")
				}
			}
		})
	}
}

func TestPruneLandedKeepsMainCheckoutIgnoredFiles(t *testing.T) {
	local, _, checkout := makeLandedCleanupRepo(t, false)
	writeFile(t, local, ".git/info/exclude", "local-settings.txt\n")
	writeFile(t, checkout, "local-settings.txt", "keep me\n")
	r := runLanded(t, checkout, landedFlags(true))
	if r.Status != syncp.StatusPruned {
		t.Fatalf("expected pruned, got %+v", r)
	}
	if got := gitOutputFile(t, checkout, "local-settings.txt"); got != "keep me\n" {
		t.Fatalf("ignored file changed: %q", got)
	}
}

func TestPruneLandedRefuses(t *testing.T) {
	cases := []struct {
		name   string
		linked bool
		setup  func(t *testing.T, local, checkout string)
		reason string
	}{
		{"tracked-edits", true, func(t *testing.T, _, checkout string) {
			writeFile(t, checkout, "tracked.txt", "uncommitted work\n")
		}, "uncommitted edits"},
		{"untracked-file", false, func(t *testing.T, _, checkout string) {
			writeFile(t, checkout, "notes.txt", "draft\n")
		}, "untracked files"},
		{"ignored-file-in-worktree", true, func(t *testing.T, local, checkout string) {
			writeFile(t, local, ".git/info/exclude", "local-settings.txt\n")
			writeFile(t, checkout, "local-settings.txt", "keep me\n")
		}, "ignored files"},
		{"branch-checked-out-elsewhere", true, func(t *testing.T, local, _ string) {
			mustRun(t, local, "git", "worktree", "add", "--force", filepath.Join(t.TempDir(), "second"), "feature/x")
		}, "also checked out"},
		{"detached-worktree-mid-rebase", true, func(t *testing.T, local, _ string) {
			busy := filepath.Join(t.TempDir(), "busy")
			mustRun(t, local, "git", "worktree", "add", "--detach", busy, "main")
			gd := gitOutput(t, busy, "rev-parse", "--absolute-git-dir")
			if err := os.MkdirAll(filepath.Join(gd, "rebase-merge"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "operation in progress"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			local, _, checkout := makeLandedCleanupRepo(t, tc.linked)
			tc.setup(t, local, checkout)
			r := runLanded(t, checkout, landedFlags(true))
			requireNotPruned(t, r, local, checkout, tc.reason)
		})
	}
}

// A commit added to the branch after the check must stop the prune.
func TestPruneLandedRefusesWhenBranchMoved(t *testing.T) {
	local, _, checkout := makeLandedCleanupRepo(t, true)
	flags := landedFlags(true)
	state := syncp.CollectState(context.Background(), checkout, flags)
	action := syncp.Decide(state, flags)
	if action.SkipReason != syncp.SkipAlreadyLanded {
		t.Fatalf("expected already-landed decision, got %+v", action)
	}
	addCommit(t, checkout, "new work after the check")
	r := syncp.Execute(context.Background(), state, action, flags, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
	requireNotPruned(t, r, local, checkout, "changed during the run")
}

// --what-if with --prune-landed describes the prune and changes nothing.
func TestPruneLandedWhatIf(t *testing.T) {
	local, _, checkout := makeLandedCleanupRepo(t, true)
	flags := landedFlags(true)
	flags.WhatIf = true
	r := runLanded(t, checkout, flags)
	if r.SkipReason != syncp.SkipAlreadyLanded || len(r.ManualSteps) != 1 ||
		!strings.Contains(r.ManualSteps[0], "--prune-landed would remove") {
		t.Fatalf("unexpected dry-run result %+v", r)
	}
	if !branchExists(local, "feature/x") {
		t.Fatal("dry run deleted the branch")
	}
}

func gitOutputFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
