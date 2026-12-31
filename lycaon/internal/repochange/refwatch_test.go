package repochange_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// seedBareGitLayout writes the .git structure the ref watcher arms on, without
// running git: HEAD, a loose branch, and the reflog directory.
func seedBareGitLayout(t *testing.T, root string) {
	t.Helper()
	gitDir := filepath.Join(root, ".git")
	testutil.FailErr(t, "mk refs", os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o755))
	testutil.FailErr(t, "mk logs", os.MkdirAll(filepath.Join(gitDir, "logs"), 0o755))
	testutil.FailErr(t, "write HEAD",
		os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write branch",
		os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"),
			[]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o644))
	testutil.FailErr(t, "write reflog",
		os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"), []byte(""), 0o644))
}

// movedBranch is a loose ref naming a different commit on each attempt.
func movedBranch(attempt int) []byte { return fmt.Appendf(nil, "%040x\n", 0xb0+attempt) }

func TestRefWatchEmitsHeadMovedForOutsideCommit(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)

	rootDir := t.TempDir()
	seedBareGitLayout(t, rootDir)

	root := canonicalTestDir(t, rootDir)
	var headMoved atomic.Int32
	var mu sync.Mutex
	var worktree [][]string
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir != root {
			return
		}
		if ev.Kind == repochange.HeadMoved && slices.Contains(ev.Sources(), repochange.SourceWatcher) {
			headMoved.Add(1)
		}
		if ev.Kind == repochange.WorktreeChanged {
			// The setup write can arrive again after the platform stream becomes live.
			if len(ev.Paths) == 1 && ev.Paths[0] == watchBarrier {
				return
			}
			mu.Lock()
			worktree = append(worktree, ev.Paths)
			mu.Unlock()
		}
	}))

	ensureLiveRoot(t, root)
	// The seeded layout predates the stream; only changes after this point count.
	repochange.ResetDebouncerForTest(t.Context())
	mu.Lock()
	worktree = nil
	mu.Unlock()

	// A commit made in an outside terminal appends the HEAD reflog and moves
	// the loose branch ref. Both also belong to the root metadata namespace.
	gitDir := filepath.Join(root, ".git")
	repochange.AwaitReport(t, "the outside commit is reported as HeadMoved",
		func(attempt int) {
			testutil.FailErr(t, "append reflog", os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"),
				fmt.Appendf(nil, "aaa bbb author <a@b> %d +0000\tcommit: outside\n", attempt), 0o644))
			testutil.FailErr(t, "move branch", os.WriteFile(filepath.Join(gitDir, "refs", "heads", "main"), movedBranch(attempt), 0o644))
		},
		func() bool { return headMoved.Load() > 0 },
		func() string {
			mu.Lock()
			gotWorktree := slices.Clone(worktree)
			mu.Unlock()
			return fmt.Sprintf("worktree=%v coverage=%+v", gotWorktree, repochange.Coverage(root))
		},
	)
	repochange.ResetDebouncerForTest(t.Context())
	mu.Lock()
	defer mu.Unlock()
	if len(worktree) != 0 {
		t.Fatalf("lazy Git metadata triggered source filesystem reconciliation: %v", worktree)
	}
}

func TestRefWatchReportsIndexChanges(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)

	rootDir := t.TempDir()
	seedBareGitLayout(t, rootDir)

	root := canonicalTestDir(t, rootDir)
	var indexChanged atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == root && ev.Kind == repochange.IndexChanged {
			indexChanged.Add(1)
		}
	}))

	ensureLiveRoot(t, root)

	// `git add` traffic reaches status through the platform stream.
	gitDir := filepath.Join(root, ".git")
	repochange.AwaitReport(t, "the index change invalidates status",
		func(attempt int) {
			content := fmt.Appendf(nil, "%d", attempt)
			for _, name := range []string{"index.lock", "index", "FETCH_HEAD"} {
				testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(gitDir, name), content, 0o644))
			}
		},
		func() bool { return indexChanged.Load() > 0 },
		func() string {
			return fmt.Sprintf("indexChanged=%d coverage=%+v", indexChanged.Load(), repochange.Coverage(root))
		},
	)
}

func TestRefWatchEmitsForLinkedWorktreeCommonDirectory(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)

	root := t.TempDir()
	common := t.TempDir()
	gitDir := filepath.Join(common, "worktrees", "linked")
	testutil.FailErr(t, "mkdir git logs", os.MkdirAll(filepath.Join(gitDir, "logs"), 0o755))
	testutil.FailErr(t, "mkdir common refs", os.MkdirAll(filepath.Join(common, "refs", "heads"), 0o755))
	testutil.FailErr(t, "write git pointer", os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o644))
	testutil.FailErr(t, "write commondir", os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o644))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write reflog", os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"), nil, 0o644))
	branch := filepath.Join(common, "refs", "heads", "main")
	testutil.FailErr(t, "write branch", os.WriteFile(branch, []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n"), 0o644))

	canonical := canonicalTestDir(t, root)
	var headMoved atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == canonical && event.Kind == repochange.HeadMoved {
			headMoved.Add(1)
		}
	}))
	ensureLiveRoot(t, root)
	repochange.ResetDebouncerForTest(t.Context())
	beforeMove := headMoved.Load()
	repochange.AwaitReport(t, "the head move is reported",
		func(attempt int) {
			testutil.FailErr(t, "move shared branch", os.WriteFile(branch, movedBranch(attempt), 0o644))
		},
		func() bool { return headMoved.Load() > beforeMove },
		func() string {
			return fmt.Sprintf("beforeMove=%d headMoved=%d coverage=%+v", beforeMove, headMoved.Load(), repochange.Coverage(root))
		},
	)
}
