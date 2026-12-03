package api

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
)

type workspaceInventoryService struct {
	recordingInventoryService
	state sourceledger.InventoryState
}

func (f *workspaceInventoryService) InventoryState(context.Context, string, sourcebranch.ID, int) (sourceledger.InventoryState, error) {
	return f.state, nil
}

// A parked project's watch rebinds on activation, and the rebinding
// reconciles the inventory it may have missed while unwatched.
func TestSourceWatchActivationReconcilesInventory(t *testing.T) {
	inventory := &workspaceInventoryService{state: sourceledger.InventoryState{Phase: sourceledger.InventoryUninitialized}}
	srv := newTestServer(t, func(d *Dependencies) {
		d.Source.WatchNeedsSeed = func(string) bool { return false }
		d.Source.SourceInventory = inventory
	})
	p := createProjectForTest(t, srv, t.TempDir())
	t.Cleanup(func() { sourcefeed.StopProjectWatch(context.Background(), p.ID) })
	drainBackground(t, srv)
	inventory.state = sourceledger.InventoryState{
		Phase: sourceledger.InventoryReady, RequestedGeneration: p.RootsGeneration,
		CompletedGeneration: p.RootsGeneration, Complete: true,
	}
	root := p.Roots[0]
	for attempt := 1; attempt <= 2; attempt++ {
		testutil.FailErr(t, "park project watch", sourcefeed.StopProjectWatch(t.Context(), p.ID))
		drainBackground(t, srv)
		before := len(inventory.snapshot())
		srv.Sources.Watch.ScheduleSourceWatch(t.Context(), p.ID)
		drainBackground(t, srv)
		if !repochange.Coverage(root.Path).Watching {
			t.Fatalf("activation %d did not rebind the root watch", attempt)
		}
		// A new watch may also request inventory through its asynchronous resync.
		requests := inventory.snapshot()[before:]
		if len(requests) == 0 {
			t.Fatalf("activation %d did not reconcile the inventory", attempt)
		}
		for _, request := range requests {
			if request.ProjectID != p.ID || request.RootsGeneration != p.RootsGeneration ||
				len(request.Roots) != 1 || request.Roots[0].ID != root.ID || request.Roots[0].Path != root.Path {
				t.Fatalf("activation %d reconciled the wrong inventory: %+v", attempt, request)
			}
		}
	}
}
