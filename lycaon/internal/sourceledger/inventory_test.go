package sourceledger

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSuspendInventoryCancelsAllBranchesAndBlocksAdmission(t *testing.T) {
	st, ctx := openLedger(t)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	testdbseed.InsertProject(t, st.sqlDB, "p2")
	started := make(chan string, 3)
	st.Inventory.inventoryReconcile = func(ctx context.Context, projectID string, _ []RootSpec) (int, error) {
		started <- projectID
		<-ctx.Done()
		return 0, ctx.Err()
	}
	otherCtx, cancelOther := context.WithCancel(ctx)
	defer cancelOther()
	done := make(chan error, 2)
	for _, branch := range []string{"", "worker"} {
		go func() {
			done <- st.Inventory.EnsureInventory(ctx, InventoryRequest{ProjectID: "p1", RootsGeneration: 1,
				Roots: []RootSpec{{ID: "r1", BranchID: sourcebranch.ID(branch), Path: "/first"}}})
		}()
	}
	otherDone := make(chan error, 1)
	go func() {
		otherDone <- st.Inventory.EnsureInventory(otherCtx, InventoryRequest{ProjectID: "p2", RootsGeneration: 1,
			Roots: []RootSpec{{ID: "r2", Path: "/second"}}})
	}()
	for range 3 {
		select {
		case <-started:
		case <-t.Context().Done():
			t.Fatal("inventory did not start")
		}
	}
	resume, err := st.Inventory.SuspendInventory(ctx, "p1")
	defer resume()
	testutil.FailErr(t, "suspend inventory", err)
	for range 2 {
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("retired inventory = %v, want cancellation", err)
		}
	}
	select {
	case err := <-otherDone:
		t.Fatalf("unrelated inventory stopped: %v", err)
	default:
	}
	if err := st.Inventory.EnsureInventory(ctx, InventoryRequest{ProjectID: "p1", RootsGeneration: 2}); !errors.Is(err, context.Canceled) {
		t.Fatalf("suspended admission = %v, want cancellation", err)
	}
	cancelOther()
	<-otherDone
	resume()
	resume()
	st.Inventory.inventoryReconcile = func(context.Context, string, []RootSpec) (int, error) { return 0, nil }
	testutil.FailErr(t, "resume new generation", st.Inventory.EnsureInventory(ctx, InventoryRequest{ProjectID: "p1", RootsGeneration: 2}))
}

func TestEnsureInventoryCoalescesAndRunsNewestRootsGeneration(t *testing.T) {
	st, ctx := openLedger(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	st.Inventory.inventoryReconcile = func(_ context.Context, _ string, roots []RootSpec) (int, error) {
		call := calls.Add(1)
		if call == 1 {
			close(started)
			<-release
		}
		return len(roots), nil
	}

	firstDone := make(chan error, 1)
	go func() {
		firstDone <- st.Inventory.EnsureInventory(ctx, InventoryRequest{
			ProjectID: "p1", RootsGeneration: 1,
			Roots: []RootSpec{{ID: "r1", Path: "/first"}},
		})
	}()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("first inventory generation did not start")
	}

	testutil.FailErr(t, "join same generation", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID: "p1", RootsGeneration: 1,
		Roots: []RootSpec{{ID: "r1", Path: "/duplicate"}},
	}))
	testutil.FailErr(t, "queue next generation", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID: "p1", RootsGeneration: 2,
		Roots: []RootSpec{{ID: "r1", Path: "/next"}, {ID: "r2", Path: "/added"}},
	}))
	close(release)
	select {
	case err := <-firstDone:
		testutil.FailErr(t, "finish inventory", err)
	case <-t.Context().Done():
		t.Fatal("inventory generations did not finish")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("inventory calls = %d, want one active plus one newer generation", got)
	}
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 2)
	testutil.FailErr(t, "inventory state", err)
	if !state.Complete || state.Phase != InventoryReady || state.CompletedGeneration != 2 || state.FileCount != 2 {
		t.Fatalf("inventory state = %+v", state)
	}
}

func TestInventoryStateIsUninitializedWithoutDurableRow(t *testing.T) {
	st, ctx := openLedger(t)
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 3)
	testutil.FailErr(t, "inventory state", err)
	if state.Complete || state.Phase != InventoryUninitialized || state.CompletedGeneration != -1 {
		t.Fatalf("inventory state = %+v", state)
	}
}

func TestInventoryJobRetirementCannotDeleteNewerJob(t *testing.T) {
	st, _ := openLedger(t)
	completed := InventoryRequest{ProjectID: "p1", RootsGeneration: 1, requestedEpoch: "epoch-1", serial: 1}
	retiring := &inventoryJob{request: completed, done: make(chan struct{})}
	st.Inventory.inventoryJobs["p1"] = retiring

	if !st.Inventory.settleInventoryJob("p1", retiring, completed, nil) {
		t.Fatal("completed inventory job did not settle")
	}
	select {
	case <-retiring.done:
	default:
		t.Fatal("settled job did not release its waiters")
	}
	newer := &inventoryJob{request: InventoryRequest{
		ProjectID: "p1", RootsGeneration: 2, requestedEpoch: "epoch-2", serial: 2,
	}, done: make(chan struct{})}
	st.Inventory.inventoryJobs["p1"] = newer
	st.Inventory.releaseInventoryJob("p1", retiring)
	if st.Inventory.inventoryJobs["p1"] != newer {
		t.Fatal("retiring job deleted the newer inventory record")
	}
}

func TestEnsureInventoryCompletesForEmptyFolder(t *testing.T) {
	st, ctx := openLedger(t)
	empty := t.TempDir()
	req := InventoryRequest{
		ProjectID: "p1", RootsGeneration: 1,
		Roots: []RootSpec{{ID: "r1", Path: empty}},
	}
	done := make(chan error, 1)
	go func() { done <- st.Inventory.EnsureInventory(ctx, req) }()
	select {
	case err := <-done:
		testutil.FailErr(t, "ensure inventory", err)
	case <-t.Context().Done():
		t.Fatal("empty-folder inventory did not finish within 5s")
	}
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "inventory state", err)
	if !state.Complete || state.Phase != InventoryReady {
		t.Fatalf("inventory state = %+v", state)
	}
	if state.FileCount != 0 {
		t.Fatalf("file count = %d, want 0", state.FileCount)
	}
}

func TestEnsureInventoryStaysCompleteWhenRescheduledForEmptyFolder(t *testing.T) {
	st, ctx := openLedger(t)
	var calls atomic.Int32
	st.Inventory.inventoryReconcile = func(context.Context, string, []RootSpec) (int, error) {
		calls.Add(1)
		return 0, nil
	}
	empty := t.TempDir()
	req := InventoryRequest{
		ProjectID: "p1", RootsGeneration: 1,
		Roots: []RootSpec{{ID: "r1", Path: empty}},
	}
	testutil.FailErr(t, "first ensure", st.Inventory.EnsureInventory(ctx, req))
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "state after first", err)
	if !state.Complete {
		t.Fatalf("first inventory incomplete: %+v", state)
	}
	for i := 0; i < 5; i++ {
		testutil.FailErr(t, "reschedule", st.Inventory.EnsureInventory(ctx, req))
		state, err = st.Inventory.InventoryState(ctx, "p1", "", 1)
		testutil.FailErr(t, "state", err)
		if !state.Complete || state.Phase != InventoryReady {
			t.Fatalf("reschedule %d left inventory incomplete: %+v", i, state)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("inventory reconciliations = %d, want 1 within the revalidation interval", got)
	}
}

func TestEnsureInventoryRevalidatesIncompleteWatcherCoverageAfterBound(t *testing.T) {
	st, ctx := openLedger(t)
	var calls atomic.Int32
	now := time.Now().UTC()
	st.Inventory.inventoryNow = func() time.Time { return now }
	st.Inventory.inventoryReconcile = func(context.Context, string, []RootSpec) (int, error) {
		calls.Add(1)
		return 0, nil
	}
	empty := t.TempDir()
	req := InventoryRequest{
		ProjectID: "p1", RootsGeneration: 1,
		Roots: []RootSpec{{ID: "r1", Path: empty}},
	}
	testutil.FailErr(t, "first ensure", st.Inventory.EnsureInventory(ctx, req))
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "state after first ensure", err)
	now = state.CompletedAt
	now = now.Add(repochange.CoverageRevalidationInterval - time.Second)
	testutil.FailErr(t, "fresh ensure", st.Inventory.EnsureInventory(ctx, req))
	if got := calls.Load(); got != 1 {
		t.Fatalf("fresh inventory reconciliations = %d, want 1", got)
	}
	now = now.Add(2 * time.Second)
	testutil.FailErr(t, "stale ensure", st.Inventory.EnsureInventory(ctx, req))
	if got := calls.Load(); got != 2 {
		t.Fatalf("stale inventory reconciliations = %d, want 2", got)
	}
}

func TestEnsureInventoryReopensAfterEpochAdvance(t *testing.T) {
	st, ctx := openLedger(t)
	empty := t.TempDir()
	req := InventoryRequest{
		ProjectID: "p1", RootsGeneration: 1,
		Roots: []RootSpec{{ID: "r1", Path: empty}},
	}
	testutil.FailErr(t, "first ensure", st.Inventory.EnsureInventory(ctx, req))
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "state after first", err)
	if !state.Complete {
		t.Fatalf("first inventory incomplete: %+v", state)
	}
	repochangetest.Touch(t, empty)
	testutil.FailErr(t, "re-ensure", st.Inventory.EnsureInventory(ctx, req))
	state, err = st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "state after re-ensure", err)
	if !state.Complete || state.Phase != InventoryReady {
		t.Fatalf("want complete after re-ensure, got %+v", state)
	}
}

func TestEnsureInventorySkipsSupersededRootsGenerationAndDeletedProject(t *testing.T) {
	st, ctx := openLedger(t)
	detached := t.TempDir()
	surviving := t.TempDir()
	t.Cleanup(func() {
		repochange.CloseRoot(detached)
		repochange.CloseRoot(surviving)
	})

	// Controlled interleaving of HandleDetachProjectRoot:
	// SuspendInventory -> DetachRoot bumps roots_generation -> CloseRoot -> resume ->
	// pre-detach scheduleWorkspaceInventory goroutine calls EnsureInventory with stale gen.
	resume, err := st.Inventory.SuspendInventory(ctx, "p1")
	testutil.FailErr(t, "suspend inventory", err)
	_, err = st.sqlDB.ExecContext(ctx, `UPDATE projects SET roots_generation = 2 WHERE id = ?`, "p1")
	testutil.FailErr(t, "advance roots_generation", err)
	repochange.CloseRoot(detached)
	resume()

	// A stale pre-detach request arriving after resume must not run or reopen a watcher.
	testutil.FailErr(t, "stale generation ensure", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 1,
		Roots:           []RootSpec{{ID: "surviving", Path: surviving}, {ID: "detached", Path: detached}},
	}))
	if cov := repochange.Coverage(detached); cov.Watching {
		t.Fatalf("stale inventory request reopened detached watcher: %+v", cov)
	}

	// A deleted project request must likewise be ignored without opening a watcher.
	testutil.FailErr(t, "deleted project ensure", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "deleted-project",
		RootsGeneration: 0,
		Roots:           []RootSpec{{ID: "detached", Path: detached}},
	}))
	if cov := repochange.Coverage(detached); cov.Watching {
		t.Fatalf("deleted project inventory request opened watcher: %+v", cov)
	}

	// Current generation still reconciles normally.
	testutil.FailErr(t, "current generation ensure", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 2,
		Roots:           []RootSpec{{ID: "surviving", Path: surviving}},
	}))
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 2)
	testutil.FailErr(t, "state after current generation", err)
	if !state.Complete || state.CompletedGeneration != 2 {
		t.Fatalf("current generation state = %+v, want complete at gen 2", state)
	}
}

func TestEnsureInventoryPropagatesProjectLookupFailureAndReleasesLock(t *testing.T) {
	st, ctx := openLedger(t)
	root := t.TempDir()
	t.Cleanup(func() { repochange.CloseRoot(root) })

	// Trigger a real SQLite lookup error distinct from sql.ErrNoRows.
	_, err := st.sqlDB.ExecContext(ctx, `ALTER TABLE projects RENAME TO projects_offline`)
	testutil.FailErr(t, "rename projects table", err)
	restored := false
	t.Cleanup(func() {
		if !restored {
			_, _ = st.sqlDB.ExecContext(context.WithoutCancel(ctx), `ALTER TABLE projects_offline RENAME TO projects`)
		}
	})

	lookupErr := st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 0,
		Roots:           []RootSpec{{ID: "r1", Path: root}},
	})
	if lookupErr == nil {
		t.Fatal("EnsureInventory with missing projects table = nil, want error")
	}
	if cov := repochange.Coverage(root); cov.Watching {
		t.Fatalf("failed project lookup opened watcher: %+v", cov)
	}
	if !st.Inventory.inventoryMu.TryLock() {
		t.Fatal("inventoryMu remained locked after project lookup failure")
	}
	activeJobs := len(st.Inventory.inventoryJobs)
	st.Inventory.inventoryMu.Unlock()
	if activeJobs != 0 {
		t.Fatalf("failed project lookup admitted %d inventory jobs, want 0", activeJobs)
	}

	// Restore table and prove inventoryMu was released so a subsequent caller succeeds.
	_, err = st.sqlDB.ExecContext(ctx, `ALTER TABLE projects_offline RENAME TO projects`)
	testutil.FailErr(t, "restore projects table", err)
	restored = true

	testutil.FailErr(t, "subsequent EnsureInventory after lookup failure", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 0,
		Roots:           []RootSpec{{ID: "r1", Path: root}},
	}))
	state, err := st.Inventory.InventoryState(ctx, "p1", "", 0)
	testutil.FailErr(t, "state after recovery", err)
	if !state.Complete || state.CompletedGeneration != 0 {
		t.Fatalf("recovered state = %+v, want complete at gen 0", state)
	}
}

func TestEnsureInventoryPreservesNewerCompletedGenerationState(t *testing.T) {
	st, ctx := openLedger(t)
	root := t.TempDir()
	olderRoot := t.TempDir()
	t.Cleanup(func() {
		repochange.CloseRoot(root)
		repochange.CloseRoot(olderRoot)
	})

	// Complete generation 2 on the default branch while seeded project generation is 0.
	testutil.FailErr(t, "complete generation 2", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 2,
		Roots:           []RootSpec{{ID: "r1", Path: root}},
	}))
	before, err := st.Inventory.InventoryState(ctx, "p1", "", 2)
	testutil.FailErr(t, "state after generation 2", err)
	if !before.Complete || before.Phase != InventoryReady || before.CompletedGeneration != 2 {
		t.Fatalf("state after gen 2 = %+v, want ready at gen 2", before)
	}
	rawBefore, err := st.queries.GetSourceInventoryState(ctx, db.GetSourceInventoryStateParams{ProjectID: "p1", BranchID: ""})
	testutil.FailErr(t, "raw stored state after generation 2", err)
	if rawBefore.Phase != string(InventoryReady) {
		t.Fatalf("raw stored phase after gen 2 = %q, want %q", rawBefore.Phase, InventoryReady)
	}

	// Issue an older ordinary request (generation 1) on the same branch; it must not
	// overwrite stored phase/requested_epoch or strand the newer ready state as queued.
	testutil.FailErr(t, "older generation 1 request", st.Inventory.EnsureInventory(ctx, InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 1,
		Roots:           []RootSpec{{ID: "r1", Path: root}, {ID: "r-old", Path: olderRoot}},
	}))
	after, err := st.Inventory.InventoryState(ctx, "p1", "", 2)
	testutil.FailErr(t, "state after older generation 1", err)
	if !after.Complete || after.Phase != InventoryReady ||
		after.CompletedGeneration != before.CompletedGeneration ||
		after.EpochToken != before.EpochToken {
		t.Fatalf("newer completed state disrupted: got %+v, want phase=%q gen=%d epoch=%q",
			after, before.Phase, before.CompletedGeneration, before.EpochToken)
	}
	rawAfter, err := st.queries.GetSourceInventoryState(ctx, db.GetSourceInventoryStateParams{ProjectID: "p1", BranchID: ""})
	testutil.FailErr(t, "raw stored state after older generation 1", err)
	if rawAfter.Phase != rawBefore.Phase ||
		rawAfter.RequestedEpoch != rawBefore.RequestedEpoch ||
		rawAfter.CompletedEpoch != rawBefore.CompletedEpoch {
		t.Fatalf("raw stored row disrupted: got phase=%q req_epoch=%q comp_epoch=%q, want phase=%q req_epoch=%q comp_epoch=%q",
			rawAfter.Phase, rawAfter.RequestedEpoch, rawAfter.CompletedEpoch,
			rawBefore.Phase, rawBefore.RequestedEpoch, rawBefore.CompletedEpoch)
	}
}

func TestEnsureInventoryInvalidatesSameGenerationWhenEpochAdvances(t *testing.T) {
	st, ctx := openLedger(t)
	root := t.TempDir()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st.Inventory.inventoryNow = func() time.Time { return now }

	var calls atomic.Int32
	st.Inventory.inventoryReconcile = func(_ context.Context, _ string, _ []RootSpec) (int, error) {
		calls.Add(1)
		return 1, nil
	}

	req := InventoryRequest{
		ProjectID:       "p1",
		RootsGeneration: 1,
		Roots:           []RootSpec{{ID: "r1", Path: root}},
		Wait:            true,
	}
	testutil.FailErr(t, "initial inventory", st.Inventory.EnsureInventory(ctx, req))
	if calls.Load() != 1 {
		t.Fatalf("initial reconcile calls = %d, want 1", calls.Load())
	}
	firstState, err := st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "first inventory state", err)

	// Within the reuse window with unchanged epoch, EnsureInventory reuses the state.
	testutil.FailErr(t, "unchanged epoch reuse", st.Inventory.EnsureInventory(ctx, req))
	if calls.Load() != 1 {
		t.Fatalf("reconcile calls after unchanged epoch = %d, want 1 (reused)", calls.Load())
	}

	// Advancing the worktree epoch within the same generation and reuse window must re-run.
	repochangetest.Touch(t, root)
	testutil.FailErr(t, "inventory after epoch advance", st.Inventory.EnsureInventory(ctx, req))
	if calls.Load() != 2 {
		t.Fatalf("reconcile calls after epoch advance = %d, want 2", calls.Load())
	}
	secondState, err := st.Inventory.InventoryState(ctx, "p1", "", 1)
	testutil.FailErr(t, "second inventory state", err)
	if secondState.EpochToken == firstState.EpochToken {
		t.Fatalf("persisted EpochToken did not advance: still %q", secondState.EpochToken)
	}
}
