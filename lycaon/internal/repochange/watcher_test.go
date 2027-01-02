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

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// canonicalTestDir matches how Notify canonicalizes a root, so an observer can
// tell its own root's events from a neighbouring test's.
func canonicalTestDir(t *testing.T, dir string) string {
	t.Helper()
	abs, err := filepath.Abs(dir)
	testutil.FailErr(t, "abs", err)
	return filepath.Clean(abs)
}

const watchBarrier = ".watch-barrier"

// ensureLiveRoot binds a watch on dir and returns once its stream reports a
// write, so a test's own writes are not made while the platform stream is
// still starting.
func ensureLiveRoot(t *testing.T, dir string) {
	t.Helper()
	root := canonicalTestDir(t, dir)
	var seen atomic.Bool
	unbind := repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == root && ev.Kind == repochange.WorktreeChanged && slices.Contains(ev.Paths, watchBarrier) {
			seen.Store(true)
		}
	})
	defer unbind()
	repochange.EnsureRoot(t.Context(), dir)
	// An opening reports the whole root, and no path that was pending with it.
	repochange.AwaitReport(t, "the watch has opened", func(int) {}, func() bool {
		repochange.ResetDebouncerForTest(t.Context())
		return repochange.Coverage(dir).Complete
	}, coverageOf(dir))
	repochange.AwaitReport(t, "the watch reports its barrier", func(attempt int) {
		testutil.FailErr(t, "write the watch barrier", os.WriteFile(filepath.Join(dir, watchBarrier), fmt.Appendf(nil, "%d", attempt), 0o644))
	}, func() bool {
		repochange.ResetDebouncerForTest(t.Context())
		return seen.Load()
	}, coverageOf(dir))
}

// coverageOf describes dir's watch for a missing report.
func coverageOf(dir string) func() string {
	return func() string { return fmt.Sprintf("coverage=%+v", repochange.Coverage(dir)) }
}

func TestWatcher_EmitsWorktreeChanged(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) }) // Cleanup follows context cancellation.
	repochangetest.Acquire(t)

	dir := t.TempDir()
	// Observers are process-global, so a test that counts every watcher event
	// also counts its neighbours'. Scope to this root.
	root := canonicalTestDir(t, dir)

	var n atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir != root {
			return
		}
		if ev.Kind == repochange.WorktreeChanged && slices.Contains(ev.Sources(), repochange.SourceWatcher) && slices.ContainsFunc(ev.Paths, func(path string) bool { return strings.HasPrefix(path, "watched-") }) {
			n.Add(1)
		}
	}))

	ensureLiveRoot(t, dir)
	repochange.AwaitReport(t, "the watcher reports WorktreeChanged", func(attempt int) {
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, fmt.Sprintf("watched-%d.txt", attempt)), []byte("hi"), 0o644))
	}, func() bool {
		repochange.ResetDebouncerForTest(t.Context())
		return n.Load() > 0
	}, coverageOf(dir))
}

func TestWatcherEmitsForFilesNamedLikeDirectories(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) }) // Cleanup follows context cancellation.
	repochangetest.Acquire(t)

	dir := t.TempDir()
	root := canonicalTestDir(t, dir)

	var mu sync.Mutex
	seen := map[string]bool{}
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir != root {
			return
		}
		if ev.Kind != repochange.WorktreeChanged || !slices.Contains(ev.Sources(), repochange.SourceWatcher) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, p := range ev.Paths {
			seen[p] = true
		}
	}))

	ensureLiveRoot(t, dir)

	want := []string{"build", "vendor", "target", "out", "coverage", "dist", ".git", ".paintedwolf"}
	// Wait for each expected path.
	missingNames := func() []string {
		mu.Lock()
		defer mu.Unlock()
		var missing []string
		for _, name := range want {
			if !seen[name] {
				missing = append(missing, name)
			}
		}
		return missing
	}
	repochange.AwaitReport(t, "the watcher reports every source-file write", func(attempt int) {
		for _, name := range missingNames() {
			testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(dir, name), fmt.Appendf(nil, "%d", attempt), 0o644))
		}
	}, func() bool {
		repochange.ResetDebouncerForTest(t.Context())
		return len(missingNames()) == 0
	}, func() string { return fmt.Sprintf("missing=%v", missingNames()) })
}

func TestEnsureRootAcceptsRootWithNestedJunk(t *testing.T) {
	repochangetest.Acquire(t)
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir .git", os.Mkdir(filepath.Join(dir, ".git"), 0o755))
	testutil.FailErr(t, "mkdir node_modules", os.Mkdir(filepath.Join(dir, "node_modules"), 0o755))
	testutil.FailErr(t, "nested", os.WriteFile(filepath.Join(dir, "node_modules", "x"), []byte("1"), 0o644))
	repochange.EnsureRoot(t.Context(), dir)
}

func TestWatcherObservesHiddenAndMetadataChildren(t *testing.T) {
	t.Cleanup(func() { repochange.ResetDebouncerForTest(context.Background()) })
	repochangetest.Acquire(t)
	dir := t.TempDir()
	root := canonicalTestDir(t, dir)
	directories := []repochange.WatchDirectory{}
	for _, name := range []string{".hidden", ".paintedwolf", ".git/objects"} {
		absolute := filepath.Join(dir, name)
		testutil.FailErr(t, "metadata directory", os.MkdirAll(absolute, 0700))
		directories = append(directories, repochange.WatchDirectory{Path: absolute})
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir != root {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, path := range event.Paths {
			seen[path] = true
		}
	}))
	ensureLiveRoot(t, dir)
	repochange.EnsureRoot(t.Context(), dir)
	repochange.SeedExistingWatch(t.Context(), dir, directories)
	repochange.AwaitReport(t, "the hidden and tool-metadata writes are reported", func(attempt int) {
		for _, name := range []string{".hidden/new.txt", ".paintedwolf/new.txt", ".git/objects/new.txt", ".git/config"} {
			testutil.FailErr(t, "write metadata child", os.WriteFile(filepath.Join(dir, name), fmt.Appendf(nil, "%d", attempt), 0600))
		}
	}, func() bool {
		repochange.ResetDebouncerForTest(t.Context())
		mu.Lock()
		defer mu.Unlock()
		if seen[".git/objects/new.txt"] || seen[".git/config"] {
			t.Fatal("lazy Git metadata triggered source reconciliation")
		}
		return seen[".hidden/new.txt"] && seen[".paintedwolf/new.txt"]
	}, coverageOf(dir))
}
