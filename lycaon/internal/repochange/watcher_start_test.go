package repochange

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWatchStartResyncPrecedesCompleteCoverage(t *testing.T) {
	root := t.TempDir()
	registry := newWatcherRegistry()
	t.Cleanup(registry.CloseAll)
	var mu sync.Mutex
	var observed []Event
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	t.Cleanup(release)
	t.Cleanup(RegisterObserver(func(_ context.Context, event Event) {
		if event.ProjectDir != root || !slices.Contains(event.Sources(), SourceWatcher) {
			return
		}
		mu.Lock()
		observed = append(observed, event)
		mu.Unlock()
		<-finish
	}))

	bind := func() uint64 {
		t.Helper()
		before := CurrentEpoch(root)
		registry.Ensure(t.Context(), root)
		coverage := registry.Coverage(root)
		cut := coverage.Opened
		if cut.BootID != before.BootID || cut.Value <= before.Value {
			t.Fatalf("binding failed to reserve a fresh epoch: before=%+v opened=%+v", before, cut)
		}
		// Match the reserved epoch, including a burst that incorrectly
		// swallowed the opening. Unrelated native events cannot stand in
		// for this bind or block delivery through a full channel.
		var event Event
		testutil.WaitFor(t, "delivery of the reserved opening", func() bool {
			mu.Lock()
			defer mu.Unlock()
			for _, ev := range observed {
				if ev.EpochBootID == cut.BootID && ev.FirstWorktreeEpoch <= cut.Value && ev.WorktreeEpoch >= cut.Value {
					event = ev
					return true
				}
			}
			return false
		})
		opening, ok := event.PureOpening()
		if !ok || opening.Incarnation != coverage.Incarnation || opening.Epoch != cut ||
			!StructuralPaths(event).Full || event.FirstWorktreeEpoch != cut.Value || event.WorktreeEpoch != cut.Value {
			t.Fatalf("expected distinct stamped opening at %+v, got %+v", cut, event)
		}
		return opening.Incarnation
	}

	initial := bind()
	if registry.Coverage(root).Complete {
		t.Fatal("coverage became complete before resync delivery finished")
	}
	release()
	testutil.WaitFor(t, "initial coverage is complete", func() bool { return registry.Coverage(root).Complete })
	// Drain both publication streams before rebinding so a pending fixture
	// creation cannot merge with it.
	wantSettle := SettleQuiet
	if !PlatformBarrierOrdered {
		wantSettle = SettleUnproven
	}
	if got := registry.SettleStatus(t.Context(), root, time.Hour); got != wantSettle {
		t.Fatalf("first binding settle = %v, want %v", got, wantSettle)
	}
	registry.CloseRoot(root)
	if bind() == initial {
		t.Fatal("reopened root reused its previous incarnation")
	}
}
