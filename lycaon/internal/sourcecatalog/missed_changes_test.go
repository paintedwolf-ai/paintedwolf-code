package sourcecatalog

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// controlCatalogClock replaces the clocks that age c's generations and returns
// how to advance them. Call it before the first read.
func controlCatalogClock(c *Catalog) (advance func(time.Duration)) {
	start := time.Now()
	var offset atomic.Int64
	now := func() time.Time { return start.Add(time.Duration(offset.Load())) }
	c.now, c.Trees.now = now, now
	return func(d time.Duration) { offset.Add(int64(d)) }
}

// silentlyChangingRoot is a completely watched folder whose watch reports none
// of the changes drop makes.
type silentlyChangingRoot struct {
	catalog *Catalog
	root    Root
	advance func(time.Duration)
	mu      sync.Mutex
	events  []repochange.Event
}

func watchSilentRoot(t *testing.T, barrier repochange.SettleStatus) *silentlyChangingRoot {
	t.Helper()
	f := &silentlyChangingRoot{}
	f.catalog, f.root = indexFixture(t)
	f.advance = controlCatalogClock(f.catalog)
	for _, name := range []string{"src/edited.go", "src/removed.go", "src/same.go"} {
		writeIndexFile(t, f.root.Path, name, "package src\n")
	}
	repochangetest.ControlStream(t, f.root.Path, barrier)
	repochangetest.Watch(t, f.root.Path)
	t.Cleanup(f.catalog.follow())
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == f.root.Path {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.events = append(f.events, ev)
		}
	}))
	return f
}

func (f *silentlyChangingRoot) drop(t *testing.T) {
	t.Helper()
	writeIndexFile(t, f.root.Path, "src/added.go", "package src\n")
	writeIndexFile(t, f.root.Path, "src/edited.go", "package src // edited\n")
	testutil.FailErr(t, "remove a file", os.Remove(filepath.Join(f.root.Path, "src/removed.go")))
}

func (f *silentlyChangingRoot) reported() []repochange.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.events)
}

// requireOneReport fails unless one event named exactly the dropped changes.
func (f *silentlyChangingRoot) requireOneReport(t *testing.T) {
	t.Helper()
	events := f.reported()
	if len(events) != 1 {
		t.Fatalf("%d events for the dropped changes, want 1: %+v", len(events), events)
	}
	got := map[string]repochange.WorktreeChangeKind{}
	for _, change := range events[0].Changes {
		got[change.Path] = change.Kind
	}
	want := map[string]repochange.WorktreeChangeKind{
		"src/added.go":   repochange.WorktreeChangeStructural,
		"src/edited.go":  repochange.WorktreeChangeContent,
		"src/removed.go": repochange.WorktreeChangeStructural,
	}
	if !maps.Equal(got, want) {
		t.Fatalf("reported changes = %v, want %v", got, want)
	}
}

// awaitPasses waits until the index's passes and what they reported are through.
func (f *silentlyChangingRoot) awaitPasses(t *testing.T) {
	t.Helper()
	store, err := f.catalog.Trees.indexStore(t.Context(), "p", f.root)
	testutil.FailErr(t, "index store", err)
	testutil.WaitFor(t, "index passes end", func() bool {
		store.mu.Lock()
		done := store.done
		store.mu.Unlock()
		if done != nil {
			<-done
		}
		repochange.SettleRootStatus(t.Context(), f.root.Path, 5*time.Second)
		store.mu.Lock()
		defer store.mu.Unlock()
		return !store.building && !store.refreshingLocked()
	})
}

func (f *silentlyChangingRoot) openIndex(t *testing.T) ([]string, TreeStatus) {
	t.Helper()
	reader, status, err := f.catalog.Trees.OpenIndex(t.Context(), "p", f.root, 0)
	testutil.FailErr(t, "open file index", err)
	if reader == nil {
		t.Fatalf("no generation is served: %+v", status)
	}
	defer func() { _ = reader.Close() }()
	return indexedPaths(t, reader, FileScope{Audience: HumanAudience}), status
}

var (
	pathsBeforeDrop = []string{"src/edited.go", "src/removed.go", "src/same.go"}
	pathsAfterDrop  = []string{"src/added.go", "src/edited.go", "src/same.go"}
)

// A watch that can lose a change without saying so vouches for the index for one
// interval. The next use after it reads the folder again behind the served
// generation and reports what it found, once.
func TestIndexFindsChangesAnUnprovenWatchDropped(t *testing.T) {
	f := watchSilentRoot(t, repochange.SettleUnproven)
	waitIndex(t, f.catalog, f.root)
	f.awaitPasses(t)
	f.drop(t)

	f.advance(repochange.CoverageRevalidationInterval - time.Minute)
	if paths, status := f.openIndex(t); !slices.Equal(paths, pathsBeforeDrop) || status.Refreshing {
		t.Fatalf("within the interval: files %v, status %+v; want the settled generation", paths, status)
	}
	f.awaitPasses(t)
	if events := f.reported(); len(events) != 0 {
		t.Fatalf("events within the interval: %+v", events)
	}

	f.advance(2 * time.Minute)
	status, err := f.catalog.Trees.IndexStatus(t.Context(), "p", f.root)
	testutil.FailErr(t, "index status after the interval", err)
	if status.State != StateReady || !status.Complete || !status.Refreshing {
		t.Fatalf("status after the interval = %+v, want the served generation marked as refreshing", status)
	}
	f.awaitPasses(t)
	paths, found := f.openIndex(t)
	if !slices.Equal(paths, pathsAfterDrop) {
		t.Fatalf("files after the interval = %v, want %v", paths, pathsAfterDrop)
	}
	f.awaitPasses(t)
	f.requireOneReport(t)

	f.advance(repochange.CoverageRevalidationInterval + time.Minute)
	f.openIndex(t)
	f.awaitPasses(t)
	if _, again := f.openIndex(t); again.Revision <= found.Revision {
		t.Fatalf("the folder was not read again: %+v", again)
	}
	f.requireOneReport(t)
}

func TestIndexTrustsAProvenWatchPastTheInterval(t *testing.T) {
	if !repochange.PlatformBarrierOrdered {
		t.Skip("no watch proves its delivery on this platform")
	}
	f := watchSilentRoot(t, repochange.SettleQuiet)
	waitIndex(t, f.catalog, f.root)
	f.awaitPasses(t)
	f.drop(t)
	f.advance(2 * repochange.CoverageRevalidationInterval)
	if paths, status := f.openIndex(t); !slices.Equal(paths, pathsBeforeDrop) || status.Refreshing {
		t.Fatalf("files %v, status %+v; want the generation the watch vouches for", paths, status)
	}
	if _, settled := f.catalog.CurrentSettled(t.Context(), "p", []Root{f.root}); settled {
		t.Fatal("a cold list is settled")
	}
	settledSnapshot(t, f.catalog, f.root)
	f.advance(2 * repochange.CoverageRevalidationInterval)
	if _, settled := f.catalog.CurrentSettled(t.Context(), "p", []Root{f.root}); !settled {
		t.Fatal("the list distrusts a proven watch")
	}
	if events := f.reported(); len(events) != 0 {
		t.Fatalf("events under a proven watch: %+v", events)
	}
}

func TestListFindsChangesAnUnprovenWatchDropped(t *testing.T) {
	f := watchSilentRoot(t, repochange.SettleUnproven)
	settledSnapshot(t, f.catalog, f.root)
	f.drop(t)
	hasAdded := func(s Snapshot) bool {
		_, ok := s.Entry(f.root.ID, "src/added.go")
		return ok
	}

	f.advance(repochange.CoverageRevalidationInterval - time.Minute)
	if list, settled := f.catalog.CurrentSettled(t.Context(), "p", []Root{f.root}); !settled || hasAdded(list) {
		t.Fatalf("within the interval: settled=%v, new file listed=%v", settled, hasAdded(list))
	}
	f.advance(2 * time.Minute)
	if list, settled := f.catalog.CurrentSettled(t.Context(), "p", []Root{f.root}); settled || list.State != StateReady || hasAdded(list) {
		t.Fatalf("after the interval: settled=%v state=%s, new file listed=%v; want the old list, unsettled", settled, list.State, hasAdded(list))
	}
	if list := settledSnapshot(t, f.catalog, f.root); !hasAdded(list) {
		t.Fatal("the list missed the new file")
	}
	testutil.WaitFor(t, "the changes are reported", func() bool {
		repochange.SettleRootStatus(t.Context(), f.root.Path, 5*time.Second)
		return len(f.reported()) > 0
	})
	settledSnapshot(t, f.catalog, f.root)
	f.requireOneReport(t)
}
