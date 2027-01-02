package repochange_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestRefWatchReportsWorktreesOfLinkedStorage(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)

	source, root := t.TempDir(), t.TempDir()
	seedBareGitLayout(t, source)
	shared, own := filepath.Join(source, ".git"), filepath.Join(root, ".git")
	testutil.FailErr(t, "mkdir objects", os.MkdirAll(filepath.Join(shared, "objects"), 0o755))
	worktrees := filepath.Join(own, "worktrees")
	testutil.FailErr(t, "mkdir worktrees", os.MkdirAll(worktrees, 0o755))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(own, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	for _, name := range []string{"config", "info", "objects", "packed-refs", "refs"} {
		testutil.FailErr(t, "link "+name, os.Symlink(filepath.Join(shared, name), filepath.Join(own, name)))
	}

	canonical := canonicalTestDir(t, root)
	var changed atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == canonical && event.Kind == repochange.RefsChanged {
			changed.Add(1)
		}
	}))
	ensureLiveRoot(t, root)
	repochange.ResetDebouncerForTest(t.Context())
	before := changed.Load()
	workDir := filepath.Join(worktrees, "work")
	testutil.FailErr(t, "register a worktree", os.Mkdir(workDir, 0o755))
	testutil.FailErr(t, "write worktree HEAD", os.WriteFile(filepath.Join(workDir, "HEAD"), []byte("ref: refs/heads/work\n"), 0o644))
	waitForRefEvent(t, "the new worktree is reported", 15*time.Second,
		func() bool { return changed.Load() > before },
		func() string {
			return fmt.Sprintf("before=%d changed=%d coverage=%+v", before, changed.Load(), repochange.Coverage(root))
		},
	)
}

// The first fetch creates the folders of its remote branches while the watch runs.
func TestRefWatchReportsAFirstFetchAndANewTag(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)
	dir := t.TempDir()
	seedBareGitLayout(t, dir)
	root := canonicalTestDir(t, dir)
	ensureLiveRoot(t, dir)
	for _, name := range []string{"refs/remotes/origin/feature/one", "refs/tags/v1"} {
		var changed, moved atomic.Int32
		unbind := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
			if ev.ProjectDir == root && ev.Kind == repochange.RefsChanged {
				changed.Add(1)
			}
			if ev.ProjectDir == root && ev.Kind == repochange.HeadMoved {
				moved.Add(1)
			}
		})
		path := filepath.Join(dir, ".git", filepath.FromSlash(name))
		testutil.FailErr(t, "make ref folder", os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write ref", os.WriteFile(path, []byte("cccccccccccccccccccccccccccccccccccccccc\n"), 0o644))
		testutil.WaitFor(t, name+" is reported", func() bool { return changed.Load() > 0 })
		unbind()
		if moved.Load() != 0 {
			t.Fatalf("%s was reported as a moved head", name)
		}
	}
}

// Deleting .git and cloning again in the same place keeps the watch.
func TestRefWatchFollowsARepositoryThatWasReplaced(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)
	dir := t.TempDir()
	seedBareGitLayout(t, dir)
	root := canonicalTestDir(t, dir)
	var headMoved, tagged atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir != root {
			return
		}
		switch ev.Kind {
		case repochange.HeadMoved:
			headMoved.Add(1)
		case repochange.RefsChanged:
			tagged.Add(1)
		case repochange.WorktreeChanged, repochange.IndexChanged:
		}
	}))
	ensureLiveRoot(t, dir)
	beforeReplace := headMoved.Load()
	testutil.FailErr(t, "remove repository", os.RemoveAll(filepath.Join(dir, ".git")))
	seedBareGitLayout(t, dir)
	testutil.FailErr(t, "advance replaced branch", os.WriteFile(filepath.Join(dir, ".git", "refs", "heads", "main"), []byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n"), 0o644))
	tags := filepath.Join(dir, ".git", "refs", "tags")
	testutil.FailErr(t, "make tag folder", os.MkdirAll(tags, 0o755))
	// A moved head includes a changed tag, so wait until the replacement is reported.
	waitForRefEvent(t, "the replacement is reported", 15*time.Second,
		func() bool { return headMoved.Load() > beforeReplace && !repochange.RefReportPendingForTest(root) },
		func() string {
			return fmt.Sprintf("beforeReplace=%d headMoved=%d pending=%t coverage=%+v", beforeReplace, headMoved.Load(), repochange.RefReportPendingForTest(root), repochange.Coverage(root))
		},
	)
	if status := repochange.SettleRootStatus(t.Context(), root, time.Minute); status == repochange.SettleUnsettled {
		t.Fatal("the replacement did not settle")
	}
	beforeTag := tagged.Load()
	testutil.FailErr(t, "write tag", os.WriteFile(filepath.Join(tags, "v1"), []byte("cccccccccccccccccccccccccccccccccccccccc\n"), 0o644))
	waitForRefEvent(t, "the tag of the new repository is reported", 15*time.Second,
		func() bool { return tagged.Load() > beforeTag },
		func() string {
			return fmt.Sprintf("beforeTag=%d tagged=%d headMoved=%d coverage=%+v", beforeTag, tagged.Load(), headMoved.Load(), repochange.Coverage(root))
		},
	)
}

func waitForRefEvent(t *testing.T, what string, timeout time.Duration, cond func() bool, diag func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s: %s", what, diag())
	}
}

// Every checkout of a repository hears of every ref. Only the one that stands on
// another commit or branch afterwards has moved.
func TestRefWatchTellsAMovedCheckoutFromNewsOfOthers(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)
	dir := t.TempDir()
	seedBareGitLayout(t, dir)
	root := canonicalTestDir(t, dir)
	git := filepath.Join(dir, ".git")
	write := func(name, content string) {
		path := filepath.Join(git, filepath.FromSlash(name))
		testutil.FailErr(t, "make folder of "+name, os.MkdirAll(filepath.Dir(path), 0o755))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(content), 0o644))
	}
	commit := func(digit string) string { return strings.Repeat(digit, 40) + "\n" }
	write("refs/heads/main", commit("a"))
	write("refs/heads/other", commit("a"))
	write("logs/refs/heads/other", "created\n")
	write("logs/HEAD", "created\n")
	write("worktrees/work/HEAD", "ref: refs/heads/other\n")
	ensureLiveRoot(t, dir)
	repochange.ResetDebouncerForTest(t.Context())

	told := make(chan repochange.Kind, 16)
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == root && (ev.Kind == repochange.HeadMoved || ev.Kind == repochange.RefsChanged) {
			told <- ev.Kind
		}
	}))
	for _, change := range []struct {
		name, file, content string
		want                repochange.Kind
	}{
		{"a commit on another branch", "refs/heads/other", commit("b"), repochange.RefsChanged},
		{"the log of another branch", "logs/refs/heads/other", "moved\n", repochange.RefsChanged},
		{"another checkout switches", "worktrees/work/HEAD", commit("b"), repochange.RefsChanged},
		{"a commit here", "refs/heads/main", commit("c"), repochange.HeadMoved},
		{"a new branch", "refs/heads/new", commit("c"), repochange.RefsChanged},
		{"a switch here", "HEAD", "ref: refs/heads/new\n", repochange.HeadMoved},
		{"a reset to the same commit", "logs/HEAD", "reset\n", repochange.HeadMoved},
		{"a switch to a packed branch", "HEAD", "ref: refs/heads/packed\n", repochange.HeadMoved},
		{"that branch is packed", "packed-refs", strings.TrimSpace(commit("d")) + " refs/heads/packed\n", repochange.HeadMoved},
		{"another branch is packed", "packed-refs", strings.TrimSpace(commit("d")) + " refs/heads/packed\n" + strings.TrimSpace(commit("e")) + " refs/heads/rest\n", repochange.RefsChanged},
		{"a detached checkout", "HEAD", commit("e"), repochange.HeadMoved},
	} {
		var got repochange.Kind
		repochange.AwaitReport(t, change.name, func(int) { write(change.file, change.content) }, func() bool {
			select {
			case got = <-told:
				return true
			default:
				return false
			}
		}, func() string { return fmt.Sprintf("coverage=%+v", repochange.Coverage(root)) })
		if got != change.want {
			t.Fatalf("%s: kind %v, want %v", change.name, got, change.want)
		}
	}
}
