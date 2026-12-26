package workerlane_test

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

type createCall struct{ viewID, parent string }

// fakeWorkspaces records branch preparation and eviction.
type fakeWorkspaces struct {
	mu       sync.Mutex
	base     string
	created  []createCall
	evicted  []string
	failNext error
	onCreate func()
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (f *fakeWorkspaces) create(viewID, parent string) (*workspace.Binding, workspace.SandboxLayout, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		seen := f.maxSeen.Load()
		if n <= seen || f.maxSeen.CompareAndSwap(seen, n) {
			break
		}
	}
	f.mu.Lock()
	hook := f.onCreate
	f.onCreate = nil
	if err := f.failNext; err != nil {
		f.failNext = nil
		f.mu.Unlock()
		return nil, workspace.SandboxLayout{}, err
	}
	f.created = append(f.created, createCall{viewID: viewID, parent: parent})
	root := filepath.Join(f.base, viewID)
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return &workspace.Binding{Root: root}, workspace.SandboxLayout{}, nil
}

func (f *fakeWorkspaces) CreateWorkerBranch(_ context.Context, _ []projectroot.RootRef, _, viewID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	return f.create(viewID, "")
}

func (f *fakeWorkspaces) CreateStackedWorkerBranch(_ context.Context, _ []projectroot.RootRef, _, viewID, parent string) (*workspace.Binding, workspace.SandboxLayout, error) {
	return f.create(viewID, parent)
}

func (f *fakeWorkspaces) EvictWorkerBranch(_ context.Context, root string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, root)
	return nil
}

type laneFixture struct {
	ws       *fakeWorkspaces
	records  *workerrecords.Store
	lanes    *workerlane.Service
	actor    workerrecords.Actor
	workerID string
	ops      atomic.Int64
}

func newLaneFixture(t *testing.T) *laneFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "lanes.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	w, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
	testutil.FailErr(t, "create worker", err)
	ws := &fakeWorkspaces{base: t.TempDir()}
	return &laneFixture{ws: ws, records: records, lanes: workerlane.New(ws, records), actor: actor, workerID: w.WorkerID}
}

func (f *laneFixture) admit(t *testing.T, facts workerlane.Facts) (workerlane.Binding, error) {
	t.Helper()
	return f.lanes.Admit(t.Context(), workerlane.Request{
		Actor: f.actor, Op: workerrecords.Op{ID: "admit-" + strconv.FormatInt(f.ops.Add(1), 10)}, WorkerID: f.workerID, Facts: facts,
	})
}

func TestLaneIsKeptForCorrectionsAndSwitchedOnLandingAndRejection(t *testing.T) {
	f := newLaneFixture(t)
	first, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)
	if first.Generation != 1 || first.Action != workerlane.ActionPrepare || f.ws.created[0].viewID != f.workerID+".1" {
		t.Fatalf("first binding = %+v, created %+v", first, f.ws.created)
	}
	kept, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true})
	testutil.FailErr(t, "correction round", err)
	if kept.Root != first.Root || kept.Generation != 1 || len(f.ws.created) != 1 {
		t.Fatalf("correction did not keep the lane: %+v", kept)
	}

	refreshed, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeLanded})
	testutil.FailErr(t, "after landing", err)
	if refreshed.Generation != 2 || refreshed.Root == first.Root || f.ws.created[1].parent != "" {
		t.Fatalf("landing did not refresh from source: %+v %+v", refreshed, f.ws.created)
	}
	if len(f.ws.evicted) != 1 || f.ws.evicted[0] != first.Root {
		t.Fatalf("evicted = %v, want the first generation", f.ws.evicted)
	}

	reset, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeRejected, PriorCheckpoint: "cp-prior"})
	testutil.FailErr(t, "after rejection", err)
	if reset.Generation != 3 || f.ws.created[2].parent != "cp-prior" {
		t.Fatalf("rejection did not reset to the prior checkpoint: %+v %+v", reset, f.ws.created)
	}
}

// A failed preparation records nothing: the lane stays on its last binding.
func TestLaneSwitchesOnlyWhenPreparationSucceeds(t *testing.T) {
	f := newLaneFixture(t)
	first, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)
	f.ws.failNext = errors.New("disk full")
	_, err = f.admit(t, workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeLanded})
	if err == nil {
		t.Fatal("failed preparation admitted")
	}
	if len(f.ws.evicted) != 0 {
		t.Fatalf("old lane evicted after a failed preparation: %v", f.ws.evicted)
	}
	kept, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true})
	testutil.FailErr(t, "lane after failure", err)
	if kept.Root != first.Root || kept.Generation != 1 {
		t.Fatalf("binding moved without a prepared view: %+v", kept)
	}
	// Only preparation is retried.
	retried, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeLanded})
	testutil.FailErr(t, "retry preparation", err)
	if retried.Generation != 2 {
		t.Fatalf("retry = %+v", retried)
	}
}

func TestLaneHoldsAndReadRoundsTouchNoWorkspace(t *testing.T) {
	f := newLaneFixture(t)
	_, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, RecoveryRequired: true})
	var hold *workerlane.HoldError
	if !errors.As(err, &hold) || hold.Reason != workerlane.HoldRecovery || !errors.Is(err, workerlane.ErrHeld) {
		t.Fatalf("hold = %v", err)
	}
	_, err = f.admit(t, workerlane.Facts{Write: true, HasLane: true})
	if !errors.Is(err, workerlane.ErrNotPrepared) {
		t.Fatalf("keep without a lane = %v", err)
	}
	read, err := f.admit(t, workerlane.Facts{})
	testutil.FailErr(t, "read round", err)
	if read.Root != "" || read.Action != workerlane.ActionSource || len(f.ws.created) != 0 {
		t.Fatalf("read round = %+v, created %v", read, f.ws.created)
	}
}

// One worker's lane operations run one at a time.
func TestLaneOperationsSerializePerWorker(t *testing.T) {
	f := newLaneFixture(t)
	_, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := f.lanes.Admit(context.Background(), workerlane.Request{
				Actor: f.actor, Op: workerrecords.Op{ID: "race-" + strconv.FormatInt(int64(i), 10)}, WorkerID: f.workerID,
				Facts: workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeLanded},
			})
			if err != nil {
				t.Errorf("admit: %v", err)
			}
		}()
	}
	wg.Wait()
	if f.ws.maxSeen.Load() != 1 {
		t.Fatalf("concurrent preparations for one worker = %d", f.ws.maxSeen.Load())
	}
	if n := len(f.ws.created); n != 9 {
		t.Fatalf("preparations = %d, want one per admission", n)
	}
}

// A reviewer's lane is a view of its sealed subject, prepared once and kept
// across its rounds.
func TestReviewerLaneIsAViewOfItsSubject(t *testing.T) {
	f := newLaneFixture(t)
	admit := func(op string) (workerlane.Binding, error) {
		return f.lanes.Admit(t.Context(), workerlane.Request{
			Actor: f.actor, Op: workerrecords.Op{ID: op}, WorkerID: f.workerID,
			Facts: workerlane.Facts{Reviewer: true, SubjectCheckpoint: "cp-subject"},
		})
	}
	first, err := admit("review-1")
	testutil.FailErr(t, "first review round", err)
	if first.Action != workerlane.ActionSubject || first.Root == "" || len(f.ws.created) != 1 || f.ws.created[0].parent != "cp-subject" {
		t.Fatalf("review view = %+v, created %+v", first, f.ws.created)
	}
	again, err := admit("review-2")
	testutil.FailErr(t, "second review round", err)
	if again.Root != first.Root || len(f.ws.created) != 1 || len(f.ws.evicted) != 0 {
		t.Fatalf("second round moved the view: %+v, created %+v", again, f.ws.created)
	}
}

func TestRefreshIdlePreparesWhileIdleAndIgnoresClosedWorker(t *testing.T) {
	f := newLaneFixture(t)
	first, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)

	refreshed, did, err := f.lanes.RefreshIdle(t.Context(), workerlane.Request{
		Actor: f.actor, Op: workerrecords.Op{ID: "idle-refresh-1"}, WorkerID: f.workerID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeLanded},
	})
	testutil.FailErr(t, "idle refresh", err)
	if !did || refreshed.Generation != 2 || refreshed.Root == first.Root {
		t.Fatalf("idle refresh = (%+v, %v)", refreshed, did)
	}

	f.ws.onCreate = func() {
		_, closeErr := f.records.Close(t.Context(), f.actor, workerrecords.Op{ID: "close-mid-prep"}, f.workerID, "withdrawn")
		testutil.FailErr(t, "close mid prep", closeErr)
	}
	late, did, err := f.lanes.RefreshIdle(t.Context(), workerlane.Request{
		Actor: f.actor, Op: workerrecords.Op{ID: "idle-refresh-late"}, WorkerID: f.workerID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LastChange: workerlane.ChangeLanded},
	})
	testutil.FailErr(t, "late refresh on closed worker", err)
	if did || late.Generation != 0 {
		t.Fatalf("closed worker accepted late preparation: (%+v, %v)", late, did)
	}
	latest, ok, err := f.records.LatestPreparation(t.Context(), f.actor, f.workerID)
	testutil.FailErr(t, "latest preparation", err)
	if !ok || latest.BindingGeneration != 2 || latest.PreparationRef != refreshed.Root {
		t.Fatalf("recorded preparation after late callback = %+v (ok=%v)", latest, ok)
	}
	if _, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true}); !errors.Is(err, workerlane.ErrClosed) {
		t.Fatalf("admit on closed worker = %v, want ErrClosed", err)
	}
}

func TestRejectedBaseAfterResetRefreshesAcrossThreeRoundsAndRetry(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "lanes-3r.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	ws := &fakeWorkspaces{base: t.TempDir()}
	svc := workerlane.New(ws, records)

	insertJob := func(jobID string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, 'coord', 'implementer', 'complete', 'p', 'b', '2026-01-01T00:00:00Z')`, jobID, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "insert job "+jobID, err)
	}
	settleResult := func(jobID, resID, cpID string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', '2026-01-01T00:01:00Z')`, resID, jobID)
		testutil.FailErr(t, "insert result "+resID, err)
		_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:01:00Z', checkpoint_id = ? WHERE job_id = ?`, cpID, jobID)
		testutil.FailErr(t, "settle round "+jobID, err)
	}

	// Base worker A with an open checkpoint result.
	wA, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-a"}, workerrecords.WorkerSpec{
		Name: "base-a", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite,
	})
	testutil.FailErr(t, "create worker A", err)
	insertJob("job-a1")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-a1"}, wA.WorkerID, workerrecords.RoundSpec{
		JobID: "job-a1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit A round 1", err)
	settleResult("job-a1", "res-a1", "cp-a1")

	// Stacked worker B depends on A's open result.
	wB, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "create-b"}, workerrecords.WorkerSpec{
		Name: "stacked-b", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BaseResultID: "res-a1",
	})
	testutil.FailErr(t, "create worker B", err)
	cpCheck := fakeCheckpoints{"cp-a1": true}

	// Round 1 of B: prepare lane on A, produce res-b1, then reject res-b1.
	insertJob("job-b1")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b1"}, wB.WorkerID, workerrecords.RoundSpec{
		JobID: "job-b1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit B round 1", err)
	facts1, err := svc.FactsFor(ctx, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B1", err)
	b1, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b1"}, WorkerID: wB.WorkerID, Facts: facts1,
	})
	testutil.FailErr(t, "admit lane B1", err)
	if b1.Action != workerlane.ActionPrepare || ws.created[0].parent != "cp-a1" {
		t.Fatalf("B1 = %+v created=%+v, want prepare on cp-a1", b1, ws.created)
	}
	settleResult("job-b1", "res-b1", "cp-b1")
	_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "rej-b1"}, "res-b1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject res-b1", err)

	// Round 2 of B: reset lane onto A, make no changes.
	insertJob("job-b2")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b2"}, wB.WorkerID, workerrecords.RoundSpec{
		JobID: "job-b2", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit B round 2", err)
	facts2, err := svc.FactsFor(ctx, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B2", err)
	b2, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b2"}, WorkerID: wB.WorkerID, Facts: facts2,
	})
	testutil.FailErr(t, "admit lane B2", err)
	if b2.Action != workerlane.ActionReset || ws.created[1].parent != "cp-a1" {
		t.Fatalf("B2 = %+v created=%+v, want reset on cp-a1", b2, ws.created)
	}
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:05:00Z' WHERE job_id = 'job-b2'`)
	testutil.FailErr(t, "settle B2 with no changes", err)

	// Base A is now rejected.
	_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "rej-a1"}, "res-a1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject res-a1", err)

	// Round 3 of B: transient failure on first attempt, then retry with the same op succeeds and refreshes from trunk.
	insertJob("job-b3")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b3"}, wB.WorkerID, workerrecords.RoundSpec{
		JobID: "job-b3", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit B round 3", err)
	facts3, err := svc.FactsFor(ctx, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B3", err)
	ws.failNext = errors.New("transient create failure")
	if _, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b3"}, WorkerID: wB.WorkerID, Facts: facts3,
	}); err == nil {
		t.Fatal("expected first B3 admit to fail on injected error")
	}
	b3, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b3"}, WorkerID: wB.WorkerID, Facts: facts3,
	})
	testutil.FailErr(t, "retry admit lane B3", err)
	if b3.Action != workerlane.ActionRefresh || ws.created[2].parent != "" {
		t.Fatalf("B3 = %+v created=%+v, want fresh trunk refresh", b3, ws.created)
	}
	// Replay with the same op returns the same binding without ErrOperationConflict.
	b3Replay, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b3"}, WorkerID: wB.WorkerID, Facts: facts3,
	})
	testutil.FailErr(t, "replay admit lane B3", err)
	if b3Replay.Root != b3.Root || b3Replay.Generation != b3.Generation {
		t.Fatalf("B3 replay = %+v, want %+v", b3Replay, b3)
	}
	// Subsequent round keeps the refreshed trunk lane.
	facts4, err := svc.FactsFor(ctx, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B4", err)
	if sel := workerlane.Select(facts4); sel.Action != workerlane.ActionKeep {
		t.Fatalf("Select(facts4) = %+v, want ActionKeep (LaneBaseResultID=%q)", sel, facts4.LaneBaseResultID)
	}
}
