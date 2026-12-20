package repochange

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A resync covers only changes accepted up to it; later changes in the same
// burst reach observers as paths, contiguous after the resync.
func TestChangesAfterPendingResyncArriveAsPaths(t *testing.T) {
	dir := t.TempDir()
	wantDir := rootKey(dir)
	var mu sync.Mutex
	var events []Event
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if rootKey(ev.ProjectDir) == wantDir {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		}
	}))
	d := newDebouncer(time.Hour)
	d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher)
	d.NotifyWorktreeChanges(t.Context(), dir, []WorktreeChange{{Path: "src/new.go", Kind: WorktreeChangeStructural}}, SourceMutation)
	d.FlushForTest(t.Context())

	mu.Lock()
	defer mu.Unlock()
	if len(events) != 2 {
		t.Fatalf("delivered %d events, want a resync then its later paths: %+v", len(events), events)
	}
	resync, later := StructuralPaths(events[0]), StructuralPaths(events[1])
	if !resync.Full || resync.Through.Value != events[0].WorktreeEpoch {
		t.Fatalf("first event = %+v, want a resync through its own generation", resync)
	}
	if later.Full || !slices.Equal(later.Paths, []string{"src/new.go"}) || !events[1].ContiguousAfter(resync.Through) {
		t.Fatalf("second event = %+v (%+v), want the later path contiguous after the resync", later, events[1])
	}
}

// A coverage resync from a healthy watch is stamped with the watch's opening.
func TestCoverageResyncCarriesWatchOpening(t *testing.T) {
	root := t.TempDir()
	registry := newWatcherRegistry()
	t.Cleanup(registry.CloseAll)
	stamped := make(chan Event, 1)
	t.Cleanup(RegisterObserver(func(_ context.Context, event Event) {
		if event.ProjectDir == root && event.OpenedEpoch != 0 {
			stamped <- event
		}
	}))
	registry.Ensure(t.Context(), root)
	opened := registry.Coverage(root).Opened
	registry.NotifyCoverageResync(t.Context(), root)
	event := testutil.Receive(t, "coverage resync", stamped)
	through := StructuralPaths(event).Through
	if opened.Value == 0 || through != opened || event.WorktreeEpoch <= opened.Value {
		t.Fatalf("coverage resync through %+v at generation %d, want the opening %+v", through, event.WorktreeEpoch, opened)
	}
}
