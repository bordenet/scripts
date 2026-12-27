package sync_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	syncp "gitsync/internal/sync"
)

// A linked worktree checked out detached at a commit origin already has
// (a release or review worktree) is a quiet no-op. Every way it could hold
// work that a person still needs keeps it a skip.
func TestRun_DetachedWorktree(t *testing.T) {
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1}
	run := func(dir string) syncp.RepoResult {
		return syncp.Run(context.Background(), dir, flags, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
	}
	detached := func(t *testing.T) string {
		t.Helper()
		local, _ := makeRepoWithFile(t)
		wt := filepath.Join(t.TempDir(), "release-1")
		mustRun(t, local, "git", "worktree", "add", "--detach", wt, "origin/main")
		return wt
	}

	t.Run("clean at published commit is a no-op", func(t *testing.T) {
		wt := detached(t)
		// Untracked build output does not count as work at risk.
		writeFile(t, wt, "build.log", "x")
		r := run(wt)
		if r.Status != syncp.StatusNoOp || !r.DetachedAtPublished {
			t.Fatalf("want NoOp with DetachedAtPublished, got %+v", r)
		}
		if syncp.IsNoteworthyResult(r) {
			t.Fatalf("published detached worktree should not be surfaced in compact mode")
		}
	})

	t.Run("unpublished commit stays a skip", func(t *testing.T) {
		wt := detached(t)
		mustRun(t, wt, "git", "-c", "user.email=t@t", "-c", "user.name=T", "commit", "--allow-empty", "-m", "local only")
		if r := run(wt); r.Status != syncp.StatusSkipped || r.SkipReason != syncp.SkipDetachedHEAD {
			t.Fatalf("want detached skip, got %+v", r)
		}
	})

	t.Run("tracked change stays a skip", func(t *testing.T) {
		wt := detached(t)
		writeFile(t, wt, "tracked.txt", "edited")
		if r := run(wt); r.Status != syncp.StatusSkipped || r.SkipReason != syncp.SkipDetachedHEAD {
			t.Fatalf("want detached skip, got %+v", r)
		}
	})

	t.Run("bisect in progress stays a skip", func(t *testing.T) {
		wt := detached(t)
		gd := gitOutput(t, wt, "rev-parse", "--absolute-git-dir")
		if err := os.WriteFile(filepath.Join(gd, "BISECT_LOG"), []byte("git bisect start\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if r := run(wt); r.Status != syncp.StatusSkipped || r.SkipReason != syncp.SkipDetachedHEAD {
			t.Fatalf("want detached skip, got %+v", r)
		}
	})

	t.Run("what-if describes the no-op", func(t *testing.T) {
		wt := detached(t)
		f := flags
		f.WhatIf = true
		r := syncp.Run(context.Background(), wt, f, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
		if r.Status != syncp.StatusNoOp || r.WhatIfAction != "detached at a commit already on origin; nothing to sync" {
			t.Fatalf("unexpected what-if result %+v", r)
		}
	})
}
