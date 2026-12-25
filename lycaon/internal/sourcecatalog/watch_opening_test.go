package sourcecatalog

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// However a project's watch binding and the first walk are ordered, an
// unchanged root is walked whole once. Resyncs that report the watch opening
// arrive before, during and after that walk; a real change accepted during the
// walk still reaches the index as a delta.
func TestWatchOpeningOrdersWalkUnchangedRootOnce(t *testing.T) {
	for _, layout := range []struct{ modules, files int }{{2, 2}, {4, 3}} {
		for _, bindFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("modules=%d files=%d bind_first=%t", layout.modules, layout.files, bindFirst), func(t *testing.T) {
				watchOpeningWalk(t, layout.modules, layout.files, bindFirst)
			})
		}
	}
}

// watchOpeningWalk runs one ordering over a controlled stream, so only the
// test's own notifications reach the catalog on every platform.
func watchOpeningWalk(t *testing.T, modules, files int, bindFirst bool) {
	c, root := indexFixture(t)
	c.Trees.watch = func(ctx context.Context, root string) error { repochange.EnsureRoot(ctx, root); return nil }
	for m := range modules {
		for f := range files {
			writeIndexFile(t, root.Path, fmt.Sprintf("module_%d/file_%d.py", m, f), "value = 1\n")
		}
	}
	repochangetest.Acquire(t)
	repochangetest.ControlStream(t, root.Path, repochange.SettleQuiet)
	t.Cleanup(repochange.RegisterObserver(c.observeRepoChange))
	deliver := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
	t.Cleanup(deliver)
	t.Cleanup(func() { repochange.CloseRoot(root.Path) })

	// The walk holds at its second module, after the first is walked.
	var mu sync.Mutex
	scans := map[string]int{}
	var order []string
	held, release := make(chan struct{}), make(chan struct{})
	releaseWalk := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseWalk)
	c.Directories.onScanDirectory = func(rootPath, dir string) {
		if rootPath != root.Path {
			return
		}
		mu.Lock()
		scans[dir]++
		if scans[dir] == 1 {
			order = append(order, dir)
		}
		hold := len(order) == 3 && scans[dir] == 1 && dir == order[2]
		mu.Unlock()
		if hold {
			close(held)
			<-release
		}
	}
	// A project binding resyncs a root its watch did not yet cover.
	bindProject := func() {
		uncovered := !repochange.Coverage(root.Path).Complete
		repochange.EnsureRoot(t.Context(), root.Path)
		if uncovered {
			repochange.NotifyCoverageResync(t.Context(), root.Path)
		}
	}

	if bindFirst {
		bindProject()
	}
	_, _, err := c.Trees.OpenIndex(t.Context(), "p", root, 0)
	testutil.FailErr(t, "start the first walk", err)
	<-held
	if !bindFirst {
		bindProject()
	}
	mu.Lock()
	walked := order[1]
	mu.Unlock()
	// The walk already listed this directory, so only a delta can add the file.
	added := walked + "/added.py"
	writeIndexFile(t, root.Path, added, "value = 2\n")
	repochange.NotifyWorktreeChangesDebouncedWithCause(t.Context(), root.Path,
		[]repochange.WorktreeChange{{Path: added, Kind: repochange.WorktreeChangeStructural}}, repochange.SourceMutation, repochange.CauseMutationEvent)
	deliver()
	releaseWalk()
	waitIndex(t, c, root)
	repochange.NotifyCoverageResync(t.Context(), root.Path)
	reader := waitIndex(t, c, root)

	if paths := indexedPaths(t, reader, FileScope{}); !slices.Contains(paths, added) {
		t.Fatalf("change during the walk was not applied: %v", paths)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) != modules+1 {
		t.Fatalf("walk visited %v; want the root and %d modules", order, modules)
	}
	for _, dir := range order {
		// Only the directory the change landed in may be read again, as a delta.
		if dir != walked && scans[dir] != 1 {
			t.Fatalf("unchanged directory %s was read %d times; want one whole-tree walk", dir, scans[dir])
		}
	}
}
