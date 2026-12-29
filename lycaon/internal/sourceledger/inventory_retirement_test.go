package sourceledger

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEnsureInventoryRetiresSupersededGenerationAtCancelableBoundary(t *testing.T) {
	st, ctx := openLedger(t)
	testdbseed.InsertProject(t, st.sqlDB, "proj-retire")
	root := t.TempDir()

	gen0Entered := make(chan struct{})
	gen0Canceled := make(chan struct{})
	var gen1Calls atomic.Int32

	st.Inventory.inventoryReconcile = func(ctx context.Context, _ string, roots []RootSpec) (int, error) {
		if len(roots) == 1 && roots[0].ID == "r-gen0" {
			close(gen0Entered)
			<-ctx.Done()
			close(gen0Canceled)
			// Return nil even after cancel to prove late publication is blocked.
			return 11, nil
		}
		gen1Calls.Add(1)
		return 22, nil
	}

	gen0Done := make(chan error, 1)
	go func() {
		gen0Done <- st.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID:       "proj-retire",
			RootsGeneration: 0,
			Roots:           []RootSpec{{ID: "r-gen0", Path: root}},
		})
	}()
	testutil.AwaitClosed(t, "gen0 entered", gen0Entered)

	// Queue newer generation 1 while generation 0 is in flight.
	var wg sync.WaitGroup
	wg.Add(1)
	var gen1Err error
	go func() {
		defer wg.Done()
		gen1Err = st.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID:       "proj-retire",
			RootsGeneration: 1,
			Roots:           []RootSpec{{ID: "r-gen1", Path: root}},
			Wait:            true,
		})
	}()

	testutil.AwaitClosed(t, "gen0 retired at cancelable boundary", gen0Canceled)
	wg.Wait()
	testutil.FailErr(t, "gen1 EnsureInventory", gen1Err)
	testutil.FailErr(t, "gen0 caller settled on newest generation", <-gen0Done)

	if gen1Calls.Load() != 1 {
		t.Fatalf("gen1 reconcile calls = %d, want 1", gen1Calls.Load())
	}
	state, err := st.Inventory.InventoryState(ctx, "proj-retire", sourcebranch.Trunk, 1)
	testutil.FailErr(t, "InventoryState", err)
	if state.CompletedGeneration != 1 || state.FileCount != 22 {
		t.Fatalf("unexpected inventory state after retirement: gen=%d files=%d", state.CompletedGeneration, state.FileCount)
	}
}

func TestForcedOlderGenerationDoesNotOverwriteNewerReadyInventory(t *testing.T) {
	st, ctx := openLedger(t)
	testdbseed.InsertProject(t, st.sqlDB, "proj-stale-force")
	root := t.TempDir()

	st.Inventory.inventoryReconcile = func(_ context.Context, _ string, _ []RootSpec) (int, error) {
		return 15, nil
	}

	testutil.FailErr(t, "complete generation 2", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "proj-stale-force",
		RootsGeneration: 2,
		Roots:           []RootSpec{{ID: "r2", Path: root}},
		Force:           true,
		Wait:            true,
	}))
	before, err := st.Inventory.InventoryState(ctx, "proj-stale-force", sourcebranch.Trunk, 2)
	testutil.FailErr(t, "state after gen 2", err)
	if before.Phase != InventoryReady || !before.Complete || before.CompletedGeneration != 2 {
		t.Fatalf("expected gen 2 ready before stale request, got %+v", before)
	}

	// A forced request carrying an older root generation must not regress the
	// newer finished state back to queued.
	testutil.FailErr(t, "older forced runInventoryGeneration", st.Inventory.runInventoryGeneration(ctx, InventoryRequest{
		ProjectID:       "proj-stale-force",
		RootsGeneration: 1,
		Roots:           []RootSpec{{ID: "r1", Path: root}},
		Force:           true,
		requestedEpoch:  "older-epoch",
	}, nil))

	after, err := st.Inventory.InventoryState(ctx, "proj-stale-force", sourcebranch.Trunk, 2)
	testutil.FailErr(t, "state after older forced generation", err)
	if after.Phase != InventoryReady || !after.Complete || after.CompletedGeneration != 2 {
		t.Fatalf("newer finished state was overwritten by older generation: %+v", after)
	}
}
