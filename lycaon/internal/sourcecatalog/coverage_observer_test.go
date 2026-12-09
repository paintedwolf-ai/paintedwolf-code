package sourcecatalog

import (
	"fmt"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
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
	catalog.Trees.invalidateTrees(root.Path, []string{"added.txt"}, repochange.Epoch{})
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
