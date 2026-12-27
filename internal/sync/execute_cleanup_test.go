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

// Execute the rendered advice against real main and linked worktrees.
// This catches advice that looks plausible but Git refuses, or loses edits.
func TestAlreadyLandedCleanupCommands(t *testing.T) {
	for _, linked := range []bool{false, true} {
		for _, dirty := range []bool{false, true} {
			name := "main"
			if linked {
				name = "linked"
			}
			if dirty {
				name += "-dirty"
			}
			t.Run(name, func(t *testing.T) {
				local, _, checkout := makeLandedCleanupRepo(t, linked)
				if dirty {
					writeFile(t, checkout, "tracked.txt", "uncommitted work\n")
					writeFile(t, checkout, "untracked.txt", "untracked work\n")
				}
				advice := landedCleanupAdvice(t, checkout, false)
				if landedCleanupAdvice(t, checkout, true) != advice {
					t.Fatal("dry run dropped or changed cleanup instructions")
				}
				if out, err := runCleanupAdvice(checkout, advice); err != nil {
					t.Fatalf("cleanup advice failed: %v\n%s\nadvice:\n%s", err, out, advice)
				}
				if !linked {
					if gitOutput(t, local, "rev-parse", "HEAD") != gitOutput(t, local, "rev-parse", "origin/main") {
						t.Fatal("main checkout not synchronized")
					}
				} else if _, err := os.Stat(checkout); !os.IsNotExist(err) {
					t.Fatalf("linked checkout still exists: %v", err)
				}
				cmd := exec.Command("git", "show-ref", "--verify", "refs/heads/feature/x")
				cmd.Dir = local
				if err := cmd.Run(); err == nil {
					t.Fatal("stale branch still exists")
				}
				if dirty {
					for _, tc := range []struct{ ref, want string }{
						{"stash:tracked.txt", "uncommitted work\n"},
						{"stash^3:untracked.txt", "untracked work\n"},
					} {
						if out := gitOutput(t, local, "show", tc.ref); out != strings.TrimSuffix(tc.want, "\n") {
							t.Fatalf("local work not preserved in %s: %q", tc.ref, out)
						}
					}
				}
			})
		}
	}
}

func TestAlreadyLandedCleanupProtectsIgnoredFiles(t *testing.T) {
	for _, scenario := range []string{"linked-worktree", "switch", "fast-forward"} {
		t.Run(scenario, func(t *testing.T) {
			linked := scenario == "linked-worktree"
			local, remote, checkout := makeLandedCleanupRepo(t, linked)
			const file = "local-settings.txt"
			const contents = "local settings to keep\n"
			writeFile(t, local, ".git/info/exclude", file+"\n")
			if !linked {
				writeFile(t, remote, file, "tracked default settings\n")
				mustRun(t, remote, "git", "add", file)
				mustRun(t, remote, "git", "commit", "-m", "add defaults")
			}
			if scenario == "switch" {
				mustRun(t, local, "git", "fetch", "origin")
				mustRun(t, local, "git", "update-ref", "refs/heads/main", "origin/main")
			}

			advice := landedCleanupAdvice(t, checkout, false)
			tip := gitOutput(t, checkout, "rev-parse", "HEAD")
			// Create the ignored file after the scan to test the execution-time guard.
			writeFile(t, checkout, file, contents)
			mustRun(t, checkout, "git", "check-ignore", file)
			out, err := runCleanupAdvice(checkout, advice)
			if err == nil {
				t.Errorf("cleanup accepted an ignored file in its way:\n%s", out)
			}
			if got, err := os.ReadFile(filepath.Join(checkout, file)); err != nil || string(got) != contents {
				t.Errorf("ignored file was not preserved: %q, %v", got, err)
			}
			if got := gitOutput(t, local, "rev-parse", "refs/heads/feature/x"); got != tip {
				t.Errorf("feature tip changed: got %s, want %s", got, tip)
			}
		})
	}

	t.Run("stash", func(t *testing.T) {
		local, _, checkout := makeLandedCleanupRepo(t, false)
		// Stash restores the tracked file at this path and can remove the local
		// directory that now occupies it, even with --include-untracked.
		writeFile(t, local, ".git/info/exclude", "tracked.txt/\n")
		path := filepath.Join(checkout, "tracked.txt")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(path, 0755); err != nil {
			t.Fatal(err)
		}
		const contents = "local settings to keep\n"
		const ignored = "tracked.txt/private.txt"
		writeFile(t, checkout, ignored, contents)
		mustRun(t, checkout, "git", "check-ignore", ignored)

		advice := landedCleanupAdvice(t, checkout, false)
		if out, err := runCleanupAdvice(checkout, advice); err == nil {
			t.Errorf("cleanup stashed over an ignored file:\n%s", out)
		}
		if got, err := os.ReadFile(filepath.Join(checkout, ignored)); err != nil || string(got) != contents {
			t.Errorf("ignored file was not preserved: %q, %v", got, err)
		}
		if got := gitOutput(t, local, "stash", "list"); got != "" {
			t.Errorf("blocked cleanup changed the stash: %s", got)
		}
	})

	t.Run("created during stash", func(t *testing.T) {
		local, _, checkout := makeLandedCleanupRepo(t, true)
		const ignored = "local-settings.txt"
		const contents = "local settings to keep\n"
		writeFile(t, local, ".git/info/exclude", ignored+"\n")
		writeFile(t, checkout, "tracked.txt", "uncommitted work\n")
		advice := landedCleanupAdvice(t, checkout, false)

		path := filepath.Join(checkout, ignored)
		t.Setenv("GITSYNC_TEST_IGNORED_PATH", path)
		hook := filepath.Join(local, ".git", "hooks", "reference-transaction")
		script := "#!/bin/sh\n" +
			"if [ \"$1\" = committed ] && grep -q ' refs/stash$'; then\n" +
			"  printf '%s\\n' 'local settings to keep' > \"$GITSYNC_TEST_IGNORED_PATH\"\n" +
			"fi\n"
		if err := os.WriteFile(hook, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}

		if out, err := runCleanupAdvice(checkout, advice); err == nil {
			t.Errorf("cleanup removed a worktree with a newly created ignored file:\n%s", out)
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != contents {
			t.Errorf("ignored file was not preserved: %q, %v", got, err)
		}
	})
}

func TestAlreadyLandedCleanupRejectsAdvancedBranch(t *testing.T) {
	t.Run("before running advice", func(t *testing.T) {
		local, _, checkout := makeLandedCleanupRepo(t, true)
		advice := landedCleanupAdvice(t, checkout, false)
		addCommit(t, checkout, "new work after scan")
		tip := gitOutput(t, checkout, "rev-parse", "HEAD")

		if out, err := runCleanupAdvice(checkout, advice); err == nil {
			t.Errorf("cleanup accepted an advanced branch:\n%s", out)
		}
		if got := gitOutput(t, local, "rev-parse", "refs/heads/feature/x"); got != tip {
			t.Errorf("feature tip changed: got %s, want %s", got, tip)
		}
		if _, err := os.Stat(checkout); err != nil {
			t.Errorf("linked checkout was not preserved: %v", err)
		}
	})

	t.Run("after cleanup starts", func(t *testing.T) {
		local, _, checkout := makeLandedCleanupRepo(t, false)
		advice := landedCleanupAdvice(t, checkout, false)
		next := gitOutput(t, local, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "new work during cleanup")
		updateRefOnCheckout(t, local, "refs/heads/feature/x", next)
		if out, err := runCleanupAdvice(checkout, advice); err == nil {
			t.Errorf("cleanup deleted a branch that advanced during execution:\n%s", out)
		}
		if got := gitOutput(t, local, "rev-parse", "refs/heads/feature/x"); got != next {
			t.Errorf("new feature tip was not preserved: got %s, want %s", got, next)
		}
	})
}

func TestAlreadyLandedCleanupRejectsChangedUpstream(t *testing.T) {
	const upstreamRef = "refs/remotes/origin/main"
	for _, scenario := range []string{"before running advice", "after cleanup starts"} {
		t.Run(scenario, func(t *testing.T) {
			linked := scenario == "before running advice"
			local, _, checkout := makeLandedCleanupRepo(t, linked)
			advice := landedCleanupAdvice(t, checkout, false)
			tip := gitOutput(t, checkout, "rev-parse", "HEAD")
			base := gitOutput(t, local, "rev-parse", "refs/heads/main")
			if linked {
				mustRun(t, local, "git", "update-ref", upstreamRef, base)
			} else {
				updateRefOnCheckout(t, local, upstreamRef, base)
			}

			if out, err := runCleanupAdvice(checkout, advice); err == nil {
				t.Errorf("cleanup accepted an upstream ref that no longer contains the change:\n%s", out)
			}
			if got := gitOutput(t, local, "rev-parse", "refs/heads/feature/x"); got != tip {
				t.Errorf("feature tip changed: got %s, want %s", got, tip)
			}
		})
	}
}

func TestAlreadyLandedCleanupProtectsBranchInDetachedWorktree(t *testing.T) {
	local, _, checkout := makeLandedCleanupRepo(t, false)
	advice := landedCleanupAdvice(t, checkout, false)
	tip := gitOutput(t, checkout, "rev-parse", "HEAD")
	other := filepath.Join(t.TempDir(), "other checkout")
	mustRun(t, local, "git", "worktree", "add", "--detach", other, "feature/x")

	if out, err := runCleanupAdvice(checkout, advice); err == nil {
		t.Errorf("cleanup deleted a branch while another worktree was detached:\n%s", out)
	}
	if got := gitOutput(t, local, "rev-parse", "refs/heads/feature/x"); got != tip {
		t.Errorf("feature tip changed: got %s, want %s", got, tip)
	}
}

func updateRefOnCheckout(t *testing.T, dir, ref, tip string) {
	t.Helper()
	// Change the ref after the preflight, when the cleanup switches to main.
	t.Setenv("GITSYNC_TEST_REF", ref)
	t.Setenv("GITSYNC_TEST_TIP", tip)
	hook := filepath.Join(dir, ".git", "hooks", "post-checkout")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ngit update-ref \"$GITSYNC_TEST_REF\" \"$GITSYNC_TEST_TIP\"\n"), 0755); err != nil {
		t.Fatal(err)
	}
}

func makeLandedCleanupRepo(t *testing.T, linked bool) (local, remote, checkout string) {
	t.Helper()
	local, remote = makeRepoWithFile(t)
	checkout = local
	if linked {
		checkout = filepath.Join(t.TempDir(), "feature checkout's dir")
		mustRun(t, local, "git", "worktree", "add", "-b", "feature/x", checkout)
	} else {
		mustRun(t, local, "git", "switch", "-c", "feature/x")
	}
	writeFile(t, checkout, "tracked.txt", "initial\nfeature change\n")
	mustRun(t, checkout, "git", "commit", "-am", "feature change")
	writeFile(t, remote, "tracked.txt", "initial\nfeature change\n")
	mustRun(t, remote, "git", "commit", "-am", "squashed feature")
	return
}

func landedCleanupAdvice(t *testing.T, dir string, whatIf bool) string {
	t.Helper()
	// Verbose: the full guarded script is only printed with --verbose;
	// a normal run shows a one-line --prune-landed hint instead.
	flags := syncp.Flags{FetchTimeout: 10, RebaseTimeout: 30, Concurrency: 1, WhatIf: whatIf, Verbose: true}
	result := syncp.Run(context.Background(), dir, flags, &syncp.StashRegistry{}, syncp.DefaultSyncer{})
	if result.SkipReason != syncp.SkipAlreadyLanded {
		t.Fatalf("expected already-landed skip, got %+v", result)
	}
	return strings.Join(result.ManualSteps, "\n")
}

func runCleanupAdvice(dir, advice string) ([]byte, error) {
	cmd := exec.Command("sh", "-e", "-c", advice)
	cmd.Dir = dir
	return cmd.CombinedOutput()
}

func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSuffix(string(out), "\n")
}
