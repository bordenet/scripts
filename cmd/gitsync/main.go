package main

import (
	"context"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"gitsync/internal/discover"
	"gitsync/internal/gitexec"
	"gitsync/internal/output"
	gosync "gitsync/internal/sync"
	"gitsync/internal/worktreelock"
)

func main() {
	flags, targetDirs := parseFlags()
	if flags.Concurrency < 1 {
		fmt.Fprintln(os.Stderr, "error: --concurrency must be >= 1")
		os.Exit(1)
	}
	if flags.FetchTimeout < 1 {
		fmt.Fprintln(os.Stderr, "error: --fetch-timeout must be >= 1 (use a larger timeout to disable retries, not 0)")
		os.Exit(1)
	}

	// Check if the shell wrapper already updated itself (GITSYNC_SELF_UPDATED).
	// Resolve to canonical path so we can match against discovered repos.
	selfUpdatedDir := ""
	selfUpdatedBranch := "main"
	if env := os.Getenv("GITSYNC_SELF_UPDATED"); env != "" {
		if abs, err := filepath.EvalSymlinks(env); err == nil {
			selfUpdatedDir = abs
		} else if abs, err := filepath.Abs(env); err == nil {
			selfUpdatedDir = abs
		}
		if b := os.Getenv("GITSYNC_SELF_UPDATED_BRANCH"); b != "" {
			selfUpdatedBranch = b
		}
	}

	// Scan all target directories, deduplicating by canonical path.
	seen := map[string]bool{}
	var repos []string
	for _, root := range targetDirs {
		for _, r := range discover.Find(root) {
			if !seen[r] {
				seen[r] = true
				repos = append(repos, r)
			}
		}
	}
	if len(repos) == 0 {
		fmt.Fprintf(os.Stderr, "No git repositories found in %s\n", strings.Join(targetDirs, ", "))
		os.Exit(0)
	}

	// Separate out the self-updated repo so it gets a synthetic "Updated" result
	// instead of a misleading "up to date".
	var selfUpdatedRepo string
	if selfUpdatedDir != "" {
		var filtered []string
		for _, r := range repos {
			canon := r
			if resolved, err := filepath.EvalSymlinks(r); err == nil {
				canon = resolved
			}
			if canon == selfUpdatedDir {
				selfUpdatedRepo = r
			} else {
				filtered = append(filtered, r)
			}
		}
		if selfUpdatedRepo != "" {
			repos = filtered
		}
	}

	// If not --all and no positional arg (interactive), show menu
	if !flags.All && len(repos) > 1 {
		repos = showMenu(repos)
		if len(repos) == 0 {
			os.Exit(0)
		}
	}

	// Build display names: path relative to the common ancestor of all scan roots.
	// Single root ~/GitHub → "Personal/superpowers-plus"
	// Multi-root ~/git + ~/GitHub → "git/Personal/superpowers-plus" vs "GitHub/Personal/superpowers-plus"
	displayRoot := commonAncestor(targetDirs)
	displayNames := make(map[string]string, len(repos))
	// Include self-updated repo in previewResults for maxNameLen calculation (non-interactive only).
	allReposForPreview := repos
	if selfUpdatedRepo != "" && flags.All {
		allReposForPreview = append([]string{selfUpdatedRepo}, repos...)
	}
	previewResults := make([]gosync.RepoResult, len(allReposForPreview))
	for i, repoPath := range allReposForPreview {
		rel, err := filepath.Rel(displayRoot, repoPath)
		if err != nil {
			rel = filepath.Base(repoPath)
		}
		displayNames[repoPath] = rel
		previewResults[i] = gosync.RepoResult{RepoPath: repoPath, DisplayName: rel}
	}
	maxNameLen := output.ComputeMaxNameLen(previewResults, 20, 48)

	totalRepos := len(repos)
	if selfUpdatedRepo != "" && flags.All {
		totalRepos++ // include self-updated repo in total count (non-interactive only)
	}

	// Root context with cancellation
	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Signal handling
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)

	registry := &gosync.StashRegistry{}
	results := make(chan gosync.RepoResult, int(math.Max(float64(len(repos)), 1)))
	sem := make(chan struct{}, flags.Concurrency)
	drainDone := make(chan struct{}) // closed by drain goroutine after MsgDone is sent

	// worktreeLocks serializes access to repos that share a common git
	// directory (git-worktrees: `git worktree add <path>` checkouts of the
	// same repo). All worktrees of one repo share refs/remotes/origin/* and
	// the object store even though each has its own HEAD/index/working files;
	// concurrent `git fetch` calls into that shared ref namespace race on
	// git's ref-lock and intermittently fail ("cannot lock ref ... is at X
	// but expected Y"). Repos with no shared common dir (the overwhelming
	// common case) never contend on any lock here.
	var worktreeLocks worktreelock.Registry
	lockFor := func(repoPath string) chan struct{} {
		commonDir := gitexec.CommonGitDir(rootCtx, repoPath)
		if commonDir == "" {
			return nil // unknown common dir -- don't force serialization on a guess
		}
		return worktreeLocks.Get(commonDir)
	}

	// Print header
	fmt.Printf("%s: %s\n",
		lipgloss.NewStyle().Bold(true).Render("Git Repository Updates"),
		strings.Join(targetDirs, ", "))

	formatter := output.NewFormatter(flags.Verbose, maxNameLen)
	start := time.Now()
	var allResults []gosync.RepoResult // written by drain goroutine, read after p.Run()
	var interruptExitCode int          // non-zero on SIGINT/SIGTERM

	// prog is created before the goroutines so they can send MsgSlowRepo directly.
	// tea.NewProgram does not start the event loop; that happens at prog.Run() below.
	prog := tea.NewProgram(
		output.NewProgressModel(totalRepos, flags.Verbose),
		tea.WithOutput(os.Stdout),
		tea.WithInput(nil),         // headless runner — disable keyboard to prevent accidental q/ctrl-c races
		tea.WithoutSignalHandler(), // we own SIGINT/SIGTERM via sigChan; suppress bubbletea's competing handler
	)

	// Launch goroutines
	for _, repo := range repos {
		go func(repoPath string) {
			// Acquire the worktree lock BEFORE the concurrency semaphore.
			// lockFor's underlying git rev-parse is a cheap, local, non-network
			// call, unlike Run()'s fetch -- so letting all goroutines race to
			// resolve/acquire it unbounded is harmless. Doing it in this order
			// (lock, then semaphore) means a goroutine waiting on a busy
			// sibling worktree does NOT hold a concurrency slot hostage and
			// starve unrelated repos; only once it actually owns the right to
			// run does it compete for a semaphore slot alongside every other
			// repo. Reversing this order would let a --concurrency-limited
			// batch of goroutines fill up entirely with siblings of one
			// worktree group, each blocked on the same lock.
			var worktreeLock chan struct{}
			if l := lockFor(repoPath); l != nil {
				select {
				case l <- struct{}{}:
					worktreeLock = l
				case <-rootCtx.Done():
					results <- gosync.RepoResult{
						RepoPath:    repoPath,
						DisplayName: displayNames[repoPath],
						Status:      gosync.StatusSkipped,
						SkipReason:  gosync.SkipCancelled,
					}
					return
				}
				defer func() { <-worktreeLock }()
			}

			// Context-aware semaphore: don't block forever if cancelled.
			select {
			case sem <- struct{}{}:
			case <-rootCtx.Done():
				results <- gosync.RepoResult{
					RepoPath:    repoPath,
					DisplayName: displayNames[repoPath],
					Status:      gosync.StatusSkipped,
					SkipReason:  gosync.SkipCancelled,
				}
				return
			}
			defer func() { <-sem }()

			displayName := displayNames[repoPath]
			syncStart := time.Now()
			// After SlowSyncThreshold, notify the TUI so it can label this repo as slow.
			// Stop() returns false when the timer has already fired — MsgSlowRepo is
			// then in-flight; the doneRepos guard in ProgressModel.Update suppresses it
			// if MsgResult arrives first.
			slowTimer := time.AfterFunc(output.SlowSyncThreshold, func() {
				prog.Send(output.MsgSlowRepo{Name: displayName, SyncStart: syncStart})
			})
			r := gosync.Run(rootCtx, repoPath, flags, registry, gosync.DefaultSyncer{})
			slowTimer.Stop()
			r.DisplayName = displayName
			results <- r
		}(repo)
	}

	// Drain goroutine: collects results and drives the TUI via p.Send.
	// Writes to allResults and interruptExitCode before closing drainDone,
	// establishing the happens-before boundary that makes the post-Run reads safe.
	// The drain goroutine's own internal timeouts (10 s result drain + 5 s stash
	// cleanup) bound its lifetime, so main can wait on drainDone unconditionally.
	go func() {
		defer signal.Stop(sigChan) // release sigChan once we're done handling signals
		send := func(r gosync.RepoResult) {
			formatted := ""
			if flags.Verbose || gosync.IsNoteworthyResult(r) {
				formatted = formatter.Format(r)
			}
			prog.Send(output.MsgResult{Result: r, Formatted: formatted})
		}

		// Inject synthetic result for the self-updated repo (shell already pulled it).
		// Synthetic results have no WhatIfAction; gate on flags.WhatIf explicitly.
		if selfUpdatedRepo != "" && flags.All {
			selfResult := gosync.RepoResult{
				RepoPath:      selfUpdatedRepo,
				DisplayName:   displayNames[selfUpdatedRepo],
				Status:        gosync.StatusUpdated,
				ParentBranch:  selfUpdatedBranch,
				CurrentBranch: selfUpdatedBranch,
			}
			allResults = append(allResults, selfResult)
			formatted := ""
			if flags.Verbose || flags.WhatIf || gosync.IsNoteworthyResult(selfResult) {
				formatted = formatter.Format(selfResult)
			}
			prog.Send(output.MsgResult{Result: selfResult, Formatted: formatted})
		}

		remaining := len(repos)
		for remaining > 0 {
			select {
			case r := <-results:
				allResults = append(allResults, r)
				send(r)
				remaining--
			case sig := <-sigChan:
				signal.Reset(os.Interrupt, syscall.SIGTERM) // restore OS default so second Ctrl-C kills immediately
				cancel()
				prog.Send(output.MsgPrint{Line: "\nInterrupted — waiting for in-flight repos to clean up..."})
				drainCtx, drainCancel := context.WithTimeout(context.Background(), 10*time.Second)
			drainLoop:
				for remaining > 0 {
					select {
					case r := <-results:
						allResults = append(allResults, r)
						send(r)
						remaining--
					case <-drainCtx.Done():
						break drainLoop
					}
				}
				drainCancel()
				// Safe stash pop for orphaned stashes.
				cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
				for _, entry := range registry.List() {
					top := gosync.TopStashMessage(cleanupCtx, entry.RepoPath)
					if top == entry.StashMessage {
						if err := gosync.PopStash(cleanupCtx, entry.RepoPath); err != nil {
							prog.Send(output.MsgPrint{Line: fmt.Sprintf("⚠ Stash pop failed in %s — run: git status, resolve, git add, git stash drop",
								filepath.Base(entry.RepoPath))})
						} else {
							registry.Remove(entry.RepoPath)
						}
					} else {
						prog.Send(output.MsgPrint{Line: fmt.Sprintf("⚠ Could not safely pop stash in %s — run: git stash list",
							filepath.Base(entry.RepoPath))})
					}
				}
				cleanupCancel()
				interruptExitCode = 130 // SIGINT
				if sig == syscall.SIGTERM {
					interruptExitCode = 143 // SIGTERM (128+15)
				}
				prog.Send(output.MsgDone{})
				close(drainDone)
				return
			}
		}
		prog.Send(output.MsgDone{})
		close(drainDone)
	}()

	_, progErr := prog.Run()

	// Wait for the drain goroutine to finish writing allResults and interruptExitCode
	// before reading them. The drain goroutine's internal timeouts guarantee it
	// terminates, so this is safe to wait on unconditionally.
	<-drainDone

	if progErr != nil && interruptExitCode == 0 {
		// Genuine renderer/tea error — not a signal we handled ourselves.
		fmt.Fprintf(os.Stderr, "error: %v\n", progErr)
		os.Exit(1)
	}

	if interruptExitCode != 0 {
		output.ShowSummary(os.Stdout, allResults, time.Since(start), flags)
		os.Exit(interruptExitCode)
	}
	if !output.ShowSummary(os.Stdout, allResults, time.Since(start), flags) {
		os.Exit(1)
	}
}

func parseFlags() (gosync.Flags, []string) {
	var (
		interactive   = flag.Bool("interactive", false, "pick repos from a menu instead of syncing all")
		verbose       = flag.Bool("verbose", false, "show per-repo detail")
		whatIf        = flag.Bool("what-if", false, "dry run: show what would happen without changing anything")
		noRebase      = flag.Bool("no-rebase", false, "skip diverged branches instead of rebasing")
		noStash       = flag.Bool("no-stash", false, "skip repos with local changes instead of stashing")
		forceRebase   = flag.Bool("force-rebase", false, "rebase pushed branches (solo repos only)")
		concurrency   = flag.Int("concurrency", int(math.Min(float64(runtime.NumCPU()), 8)), "max parallel repos")
		fetchTimeout  = flag.Int("fetch-timeout", 180, "per-attempt fetch timeout in seconds (>=1); total retry budget is 3x")
		rebaseTimeout = flag.Int("rebase-timeout", 120, "per-repo rebase timeout in seconds")
		pruneLanded   = flag.Bool("prune-landed", false, "remove local branches (and their linked worktrees) already landed upstream under a different SHA; same guards as the printed cleanup")
		skipRecent    = flag.Int("skip-recent", 0, "skip repos whose FETCH_HEAD was written within N seconds (0=disabled)")
		// Deprecated/compat flags — accepted silently, have no effect.
		_ = flag.Bool("all", false, "")
		_ = flag.Bool("merge", false, "")
		_ = flag.String("dir", ".", "")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: gitsync [flags] [DIR...]\n\n")
		fmt.Fprintf(os.Stderr, "Syncs all git repos found under DIR (default: current directory).\n")
		fmt.Fprintf(os.Stderr, "Multiple directories may be specified; results are deduplicated.\n\n")
		fmt.Fprintf(os.Stderr, "Flags:\n")
		flag.VisitAll(func(f *flag.Flag) {
			if f.Usage == "" {
				return // skip deprecated/compat flags
			}
			fmt.Fprintf(os.Stderr, "  --%-20s %s\n", f.Name, f.Usage)
		})
	}
	flag.Parse()

	// Positional args specify root directories to scan.
	var targetDirs []string
	if flag.NArg() > 0 {
		for _, arg := range flag.Args() {
			abs, err := filepath.Abs(arg)
			if err != nil {
				abs = arg
			}
			targetDirs = append(targetDirs, abs)
		}
	} else {
		abs, err := filepath.Abs(".")
		if err != nil {
			abs = "."
		}
		targetDirs = []string{abs}
	}

	f := gosync.Flags{
		All:           !*interactive, // sync-all is the default; --interactive opts out
		Verbose:       *verbose,
		WhatIf:        *whatIf,
		NoRebase:      *noRebase,
		NoStash:       *noStash,
		ForceRebase:   *forceRebase,
		Concurrency:   *concurrency,
		FetchTimeout:  *fetchTimeout,
		RebaseTimeout: *rebaseTimeout,
		SkipRecent:    *skipRecent,
		PruneLanded:   *pruneLanded,
	}
	return f, targetDirs
}

func showMenu(repos []string) []string {
	fmt.Println("Select a repository to update:")
	for i, r := range repos {
		fmt.Printf("  %3d) %s\n", i+1, filepath.Base(r))
	}
	fmt.Println()
	var choice string
	fmt.Print("Enter number (or 'all'): ")
	fmt.Scanln(&choice)
	fmt.Println()

	if choice == "all" {
		return repos
	}
	var n int
	if _, err := fmt.Sscanf(choice, "%d", &n); err != nil || n < 1 || n > len(repos) {
		fmt.Fprintln(os.Stderr, "Invalid selection.")
		return nil
	}
	return repos[n-1 : n]
}

// commonAncestor returns the longest common directory prefix of dirs.
// For ["/Users/matt/git", "/Users/matt/GitHub"] → "/Users/matt"
// For ["/Users/matt/GitHub"] → "/Users/matt/GitHub"
func commonAncestor(dirs []string) string {
	if len(dirs) == 0 {
		return "."
	}
	if len(dirs) == 1 {
		return dirs[0]
	}
	split := func(d string) []string {
		return strings.Split(filepath.Clean(d), string(filepath.Separator))
	}
	parts := split(dirs[0])
	for _, d := range dirs[1:] {
		dp := split(d)
		common := 0
		for common < len(parts) && common < len(dp) && parts[common] == dp[common] {
			common++
		}
		parts = parts[:common]
	}
	if len(parts) == 0 {
		return string(filepath.Separator)
	}
	result := strings.Join(parts, string(filepath.Separator))
	if result == "" {
		return string(filepath.Separator)
	}
	return result
}
