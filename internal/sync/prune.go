package sync

import (
	"context"
	"fmt"
	"time"

	"gitsync/internal/gitexec"
)

// pruneLanded carries out the already-landed cleanup itself, for --prune-landed.
// It applies the same guards as the commands alreadyLandedManualSteps prints,
// and checks every one of them before it changes anything:
//
//   - no tracked edits and no untracked files in the checkout (it never stashes);
//   - for a linked worktree, no ignored files, since removing the worktree would
//     delete them;
//   - HEAD, the branch tip and the upstream are still the commits CollectState saw;
//   - no other worktree has the branch checked out, and no detached worktree is
//     part-way through a rebase, merge, bisect, cherry-pick or revert (it might be
//     operating on this branch);
//   - the branch ref is deleted with update-ref, verifying the upstream and the
//     branch tip in the same transaction.
//
// It deletes only the local branch, never the remote one.
//
// refused is a short reason when a guard stopped it before any change; err is
// set when a git command failed part-way. Both empty means the branch (and its
// linked worktree, if any) is gone.
func pruneLanded(ctx context.Context, state RepoState, timeout time.Duration) (refused string, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	checkout := state.RepoPath
	branchRef := "refs/heads/" + state.CurrentBranch
	upstreamRef := "refs/remotes/origin/" + state.ParentBranch
	linked := state.LinkedWorktreeMain != ""

	if state.HasLocalChanges {
		return "uncommitted edits in the checkout", nil
	}
	untracked, err := gitexec.Run(ctx, checkout, "ls-files", "--others", "--exclude-standard")
	if err != nil {
		return "", fmt.Errorf("listing untracked files: %w", err)
	}
	if untracked != "" {
		return "untracked files in the checkout", nil
	}
	if linked {
		ignored, err := gitexec.Run(ctx, checkout, "ls-files", "--others", "--ignored", "--exclude-standard")
		if err != nil {
			return "", fmt.Errorf("listing ignored files: %w", err)
		}
		if ignored != "" {
			return "ignored files in the worktree would be deleted with it", nil
		}
	}

	head, _ := gitexec.Run(ctx, checkout, "symbolic-ref", "-q", "HEAD")
	tip, _ := gitexec.Run(ctx, checkout, "rev-parse", "--verify", "-q", branchRef)
	upstream, _ := gitexec.Run(ctx, checkout, "rev-parse", "--verify", "-q", upstreamRef)
	if head != branchRef || tip != state.LocalSHA || upstream != state.RemoteSHA {
		return "checkout, branch tip or upstream changed during the run; run again", nil
	}

	worktrees, err := gitexec.Worktrees(ctx, checkout)
	if err != nil {
		return "", fmt.Errorf("listing worktrees: %w", err)
	}
	for _, wt := range worktrees {
		if gitexec.SamePath(wt.Path, checkout) || wt.Bare {
			continue
		}
		if wt.Branch == branchRef {
			return "branch is also checked out in " + wt.Path, nil
		}
		if wt.Detached && gitexec.OperationInProgress(ctx, wt.Path) {
			return "detached worktree " + wt.Path + " has an operation in progress", nil
		}
	}

	// Every guard passed. From here a failure is an error, not a refusal.
	refDir := checkout
	if linked {
		refDir = state.LinkedWorktreeMain
		// No --force: git itself refuses a worktree with edits or untracked files.
		if _, err := gitexec.Run(ctx, refDir, "worktree", "remove", "--", checkout); err != nil {
			return "", err
		}
	} else {
		if _, err := gitexec.Run(ctx, checkout, "switch", "--no-overwrite-ignore", "--", state.ParentBranch); err != nil {
			return "", err
		}
		if _, err := gitexec.Run(ctx, checkout, "merge", "--ff-only", "--no-overwrite-ignore", state.RemoteSHA); err != nil {
			return "", err
		}
	}

	input := fmt.Sprintf("verify %s %s\ndelete %s %s\n", upstreamRef, state.RemoteSHA, branchRef, state.LocalSHA)
	if _, err := gitexec.RunInput(ctx, refDir, input, "update-ref", "--no-deref", "--stdin"); err != nil {
		return "", fmt.Errorf("deleting %s: %w", branchRef, err)
	}
	return "", nil
}

// landedHint is the one line shown under an already-landed skip in a normal
// run, in place of the full cleanup script (which --verbose still prints).
const landedHint = "rerun with --prune-landed to remove it (--verbose prints the manual commands)"

// landedSteps returns what to print under an already-landed skip: the full
// guarded cleanup script with --verbose, otherwise the one-line hint.
func landedSteps(state RepoState, flags Flags) []string {
	if flags.Verbose {
		return alreadyLandedManualSteps(state)
	}
	return []string{landedHint}
}
