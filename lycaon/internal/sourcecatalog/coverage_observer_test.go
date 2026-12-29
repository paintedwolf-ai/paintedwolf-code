package sourcecatalog

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

type coverageRecorder struct {
	mu    sync.Mutex
	heard []CoverageChange
}

func (r *coverageRecorder) observe(change CoverageChange) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heard = append(r.heard, change)
}

func (r *coverageRecorder) changes() []CoverageChange {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]CoverageChange(nil), r.heard...)
}

// settledAfter reports whether n changes arrived and the last one settled coverage.
func (r *coverageRecorder) settledAfter(n int) bool {
	heard := r.changes()
	if len(heard) < n {
		return false
	}
	last := heard[len(heard)-1].Status
	return last.Complete && !last.Refreshing
}

// A change on its way is not in the index yet, so the index does not call
// itself current, whatever else arrives meanwhile, and does not read the whole
// tree for it. The end of the delivery reaches every reader that was told.
func TestIndexIsNotCurrentWhileAChangeIsUnderWay(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		indexed    bool
	}{
		{name: "new_file", path: "late.txt", indexed: true},
		{name: "path_the_index_leaves_out", path: "lib/late.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog, root := indexFixture(t)
			catalog.SetScopes(testScopes{plane: sourcescope.Plane{BoundaryDirectories: []string{"lib"}}})
			writeIndexFile(t, root.Path, "lib/old.txt", "")
			repochangetest.Acquire(t)
			repochangetest.ControlStream(t, root.Path, repochange.SettleQuiet)
			repochange.EnsureRoot(t.Context(), root.Path)
			t.Cleanup(func() { repochange.CloseRoot(root.Path) })
			testutil.WaitFor(t, "root watch is complete", func() bool { return repochange.Coverage(root.Path).Complete })
			t.Cleanup(catalog.follow())
			testutil.FailErr(t, "close first reader", waitIndex(t, catalog, root).Close())
			store, err := catalog.Trees.indexStore(t.Context(), "p", root)
			testutil.FailErr(t, "index store", err)
			recorder := &coverageRecorder{}
			t.Cleanup(catalog.Trees.ObserveCoverage(recorder.observe))
			deliver := sync.OnceFunc(repochange.UseDebounce(t.Context(), time.Hour))
			t.Cleanup(deliver)

			store.mu.Lock()
			swept := store.swept
			store.mu.Unlock()
			writeIndexFile(t, root.Path, tc.path, "")
			repochange.NotifyWorktreeDebounced(t.Context(), root.Path, []string{tc.path}, repochange.SourceWatcher)
			repochange.Notify(t.Context(), repochange.Event{ProjectDir: root.Path, Kind: repochange.IndexChanged})
			reader, status, err := catalog.Trees.OpenIndex(t.Context(), "p", root, 0)
			testutil.FailErr(t, "open while the change is under way", err)
			testutil.FailErr(t, "close reader", reader.Close())
			store.mu.Lock()
			walking := store.refreshingLocked() || store.swept != swept
			store.mu.Unlock()
			if !status.Refreshing || walking {
				t.Fatalf("status = %+v walking=%t, want a generation that waits for its change", status, walking)
			}

			type opened struct {
				status TreeStatus
				found  bool
				err    error
			}
			joined := make(chan opened, 1)
			go func() {
				reader, status, err := catalog.Trees.OpenIndex(t.Context(), "p", root, time.Minute)
				if err != nil {
					joined <- opened{err: err}
					return
				}
				defer func() { _ = reader.Close() }()
				var count int
				err = reader.tx.QueryRowContext(t.Context(), "SELECT count(*) FROM nodes WHERE path=?", tc.path).Scan(&count)
				joined <- opened{status: status, found: count == 1, err: err}
			}()
			deliver()
			got := <-joined
			testutil.FailErr(t, "join the change", got.err)
			if got.status.Refreshing || got.found != tc.indexed {
				t.Fatalf("joined reader = %+v, want a current index with the file: %t", got, tc.indexed)
			}
			testutil.WaitFor(t, "the told reader hears of a current index", func() bool { return recorder.settledAfter(1) })
		})
	}
}

type coverageMeaning struct {
	State      State
	Complete   bool
	Refreshing bool
}

func TestCoverageObserverHearsCoverageChangesNotBatches(t *testing.T) {
	catalog, root := indexFixture(t)
	catalog.SetScopes(testScopes{})
	// Enough rows that discovery publishes several batches before its final generation.
	for i := range 3*indexPublishEntries + 1 {
		writeIndexFile(t, root.Path, fmt.Sprintf("d%02d/f%05d.txt", i%16, i), "")
	}
	recorder := &coverageRecorder{}
	stop := catalog.Trees.ObserveCoverage(recorder.observe)
	defer stop()

	_, _, err := catalog.Trees.OpenIndex(t.Context(), "p", root, 0)
	testutil.FailErr(t, "start discovery", err)
	testutil.WaitFor(t, "discovery settles", func() bool { return recorder.settledAfter(1) })
	store, err := catalog.Trees.indexStore(t.Context(), "p", root)
	testutil.FailErr(t, "index store", err)
	if batches := store.work.publishedBatches.Load(); batches < 3 {
		t.Fatalf("published batches = %d, want several", batches)
	}

	writeIndexFile(t, root.Path, "added.txt", "")
	catalog.InvalidateRoot(root.Path, "added.txt")
	testutil.WaitFor(t, "refresh settles", func() bool { return recorder.settledAfter(5) })
	testutil.FailErr(t, "drain discovery", catalog.Drain(t.Context()))

	want := []coverageMeaning{
		{StateWarming, false, true},
		{StateReady, false, true},
		{StateReady, true, false},
		{StateReady, true, true},
		{StateReady, true, false},
	}
	heard := recorder.changes()
	got := make([]coverageMeaning, len(heard))
	for i, change := range heard {
		if change.ProjectID != "p" || change.RootID != root.ID {
			t.Fatalf("change %d addressed %q/%q", i, change.ProjectID, change.RootID)
		}
		got[i] = coverageMeaning{change.Status.State, change.Status.Complete, change.Status.Refreshing}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("coverage changes = %+v, want %+v", got, want)
	}
}
