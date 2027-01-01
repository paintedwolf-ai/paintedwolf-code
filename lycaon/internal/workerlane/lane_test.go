package workerlane_test

import (
	"context"
	"errors"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

type createCall struct{ viewID, parent string }

// fakeWorkspaces records branch preparation and eviction.
type fakeWorkspaces struct {
	mu       sync.Mutex
	base     string
	created  []createCall
	evicted  []string
	failRead error
	failNext error
	onCreate func()
	inFlight atomic.Int32
	maxSeen  atomic.Int32
}

func (f *fakeWorkspaces) CheckFolder(ctx context.Context, _ string) error {
	if f.failRead != nil {
		return f.failRead
	}
	return ctx.Err()
}

func (f *fakeWorkspaces) DiscardUnboundBranch(ctx context.Context, _ []projectroot.RootRef, _, _ string, confirm func(context.Context) error) error {
	return confirm(ctx)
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

func (f *fakeWorkspaces) DestroyWorkerWorkspace(_ context.Context, binding *workspace.Binding) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, binding.Root)
	return nil
}

type laneFixture struct {
	database *db.Store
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
	return &laneFixture{database: sqlDB, ws: ws, records: records, lanes: workerlane.New(ws, records), actor: actor, workerID: w.WorkerID}
}

func (f *laneFixture) admit(t *testing.T, facts workerlane.Facts) (workerlane.Binding, error) {
	t.Helper()
	if facts.HasLane {
		latest, _, err := f.records.LatestPreparation(t.Context(), f.actor, f.workerID)
		testutil.FailErr(t, "latest preparation", err)
		facts.Generation = latest.BindingGeneration
	}
	return f.lanes.Admit(t.Context(), workerlane.Request{
		Actor: f.actor, Op: workerrecords.Op{ID: "admit-" + strconv.FormatInt(f.ops.Add(1), 10)}, WorkerID: f.workerID, Facts: facts,
	})
}

func TestLaneCannotStartWithoutWorkspaces(t *testing.T) {
	records := workerrecords.New(testdbfixture.Open(t, "unconfigured.db"))
	for _, tc := range []struct {
		name string
		ws   workerlane.Workspaces
	}{
		{"missing", nil},
		{"uninitialized", (*fakeWorkspaces)(nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("constructed a lane with no workspace service")
				}
			}()
			workerlane.New(tc.ws, records)
		})
	}
}

func TestLaneIsKeptForCorrectionsAndSwitchedOnLandingAndRejection(t *testing.T) {
	f := newLaneFixture(t)
	first, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)
	if first.Generation != 1 || first.Action != workerlane.ActionPrepare || f.ws.created[0].viewID != filepath.Base(first.Root) {
		t.Fatalf("first binding = %+v, created %+v", first, f.ws.created)
	}
	kept, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true})
	testutil.FailErr(t, "correction round", err)
	if kept.Root != first.Root || kept.Generation != 1 || len(f.ws.created) != 1 {
		t.Fatalf("correction did not keep the lane: %+v", kept)
	}

	refreshed, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LaneLanded: true})
	testutil.FailErr(t, "after landing", err)
	if refreshed.Generation != 2 || refreshed.Root == first.Root || f.ws.created[1].parent != "" {
		t.Fatalf("landing did not refresh from source: %+v %+v", refreshed, f.ws.created)
	}
	if len(f.ws.evicted) != 0 {
		t.Fatalf("discarded a published generation: %v", f.ws.evicted)
	}

	reset, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LaneRefused: true, BuildFrom: "cp-prior"})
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
	_, err = f.admit(t, workerlane.Facts{Write: true, HasLane: true, LaneLanded: true})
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
	retried, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LaneLanded: true})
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

// One worker's lane operations run one at a time, and those that read the lane
// before it switched get that switch instead of another one.
func TestLaneOperationsSerializePerWorker(t *testing.T) {
	f := newLaneFixture(t)
	_, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			winner, err := f.lanes.Admit(context.Background(), workerlane.Request{
				Actor: f.actor, Op: workerrecords.Op{ID: "race-" + strconv.FormatInt(int64(i), 10)}, WorkerID: f.workerID,
				Facts: workerlane.Facts{Write: true, HasLane: true, LaneLanded: true, Generation: 1},
			})
			if err != nil {
				t.Errorf("admit: %v", err)
			} else if winner.Root == "" || winner.Generation != 2 {
				t.Errorf("unusable winning generation: %+v", winner)
			}
		}()
	}
	wg.Wait()
	if f.ws.maxSeen.Load() != 1 {
		t.Fatalf("concurrent preparations for one worker = %d", f.ws.maxSeen.Load())
	}
	if n := len(f.ws.created); n != 2 {
		t.Fatalf("preparations = %d, want the first and one switch", n)
	}
}

// A reviewer's lane is a view of its sealed subject, prepared once and kept
// across its rounds.
func TestReviewerLaneIsAViewOfItsSubject(t *testing.T) {
	f := newLaneFixture(t)
	lost := false
	admit := func(op string) (workerlane.Binding, error) {
		return f.lanes.Admit(t.Context(), workerlane.Request{
			Actor: f.actor, Op: workerrecords.Op{ID: op}, WorkerID: f.workerID,
			Facts: workerlane.Facts{Reviewer: true, SubjectCheckpoint: "cp-subject", HasLane: lost, LaneLost: lost, Generation: 1},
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
	lost = true
	replaced, err := admit("review-3")
	testutil.FailErr(t, "review round after the view was lost", err)
	if replaced.Root == first.Root || replaced.Generation != 2 || len(f.ws.created) != 2 || f.ws.created[1].parent != "cp-subject" {
		t.Fatalf("lost view was not replaced: %+v, created %+v", replaced, f.ws.created)
	}
	winner, err := admit("review-3-again")
	testutil.FailErr(t, "review round that lost the race", err)
	if winner.Root != replaced.Root || len(f.ws.created) != 2 {
		t.Fatalf("a newer view was replaced: %+v, created %+v", winner, f.ws.created)
	}
}

func TestRefreshIdlePreparesWhileIdleAndIgnoresClosedWorker(t *testing.T) {
	f := newLaneFixture(t)
	first, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first round", err)

	refreshed, did, err := f.lanes.RefreshIdle(t.Context(), workerlane.Request{
		Actor: f.actor, Op: workerrecords.Op{ID: "idle-refresh-1"}, WorkerID: f.workerID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LaneLanded: true, Generation: 1},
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
		Facts: workerlane.Facts{Write: true, HasLane: true, LaneLanded: true, Generation: 2},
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

func TestSwitchProtectsAJobThatStillNamesTheOldGeneration(t *testing.T) {
	f := newLaneFixture(t)
	first, err := f.admit(t, workerlane.Facts{Write: true})
	testutil.FailErr(t, "first preparation", err)
	_, err = f.database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, agent_type, status, prompt, brief, created_at, workspace_relpath)
		VALUES ('prior', ?, 'implementer', 'failed', 'p', 'b', '2026-01-01T00:00:00Z', ?)`,
		testdbseed.DefaultProjectID, "worker-branches/project/"+filepath.Base(first.Root))
	testutil.FailErr(t, "retain earlier result", err)
	next, err := f.admit(t, workerlane.Facts{Write: true, HasLane: true, LaneLanded: true})
	testutil.FailErr(t, "land a subsequent result", err)
	if first.Root == next.Root || len(f.ws.evicted) != 0 {
		t.Fatalf("kept=%s current=%s evicted=%v", first.Root, next.Root, f.ws.evicted)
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
			VALUES (?, ?, 'coord', 'implementer', 'running', 'p', 'b', '2026-01-01T00:00:00Z')`, jobID, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "insert job "+jobID, err)
	}
	settleResult := func(jobID, resID, cpID string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
		testutil.FailErr(t, "complete job "+jobID, err)
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', '2026-01-01T00:01:00Z')`, resID, jobID)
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
	facts1, err := svc.FactsFor(ctx, fakeState{}, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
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
	facts2, err := svc.FactsFor(ctx, fakeState{holds: "cp-b1"}, stackedResults("cp-b1"), cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B2", err)
	b2, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b2"}, WorkerID: wB.WorkerID, Facts: facts2,
	})
	testutil.FailErr(t, "admit lane B2", err)
	if b2.Action != workerlane.ActionReset || ws.created[1].parent != "cp-a1" {
		t.Fatalf("B2 = %+v created=%+v, want reset on cp-a1", b2, ws.created)
	}
	_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:05:00Z', checkpoint_id = '' WHERE job_id = 'job-b2'`)
	testutil.FailErr(t, "settle B2 with no changes", err)

	// Base A is now rejected.
	_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "rej-a1"}, "res-a1", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject res-a1", err)

	// Round 3 of B: fail on the second step inside RecordPreparation (deleting base dependency),
	// verify the preparation did not commit, then retry with the same op and verify it succeeds.
	insertJob("job-b3")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b3"}, wB.WorkerID, workerrecords.RoundSpec{
		JobID: "job-b3", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit B round 3", err)
	facts3, err := svc.FactsFor(ctx, fakeState{}, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B3", err)
	prepBefore, _, err := records.LatestPreparation(ctx, actor, wB.WorkerID)
	testutil.FailErr(t, "latest prep before fault", err)
	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER fail_base_dep_delete BEFORE DELETE ON worker_dependencies WHEN OLD.dependency_key = 'base' BEGIN SELECT RAISE(ABORT, 'injected base delete failure'); END`)
	testutil.FailErr(t, "install base delete fault trigger", err)
	if _, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b3"}, WorkerID: wB.WorkerID, Facts: facts3,
	}); err == nil {
		t.Fatal("expected first B3 admit to fail on injected base dependency delete error")
	}
	prepAfterFault, _, err := records.LatestPreparation(ctx, actor, wB.WorkerID)
	testutil.FailErr(t, "latest prep after fault", err)
	if prepAfterFault.Generation != prepBefore.Generation {
		t.Fatalf("faulty delete committed preparation gen %d (was %d)", prepAfterFault.Generation, prepBefore.Generation)
	}
	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER fail_base_dep_delete`)
	testutil.FailErr(t, "drop base delete fault trigger", err)
	b3, err := svc.Admit(ctx, workerlane.Request{
		Actor: actor, Op: workerrecords.Op{ID: "lane:job-b3"}, WorkerID: wB.WorkerID, Facts: facts3,
	})
	testutil.FailErr(t, "retry admit lane B3", err)
	if b3.Action != workerlane.ActionRefresh || ws.created[len(ws.created)-1].parent != "" {
		t.Fatalf("B3 = %+v created=%+v, want fresh trunk refresh", b3, ws.created)
	}
	if baseRes := baseResultOf(t, records, actor, "job-b3"); baseRes != "" {
		t.Fatalf("base of job-b3 after retry = %q, want empty", baseRes)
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
	facts4, err := svc.FactsFor(ctx, fakeState{}, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B4", err)
	if sel := workerlane.Select(facts4); sel.Action != workerlane.ActionKeep {
		t.Fatalf("Select(facts4) = %+v, want ActionKeep (LaneBaseResultID=%q)", sel, facts4.LaneBaseResultID)
	}
}

func TestResetToOwnUnlandedRoundPreservesOpenBaseDependency(t *testing.T) {
	ctx := t.Context()
	sqlDB := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
	ws := &fakeWorkspaces{}
	svc := workerlane.New(ws, records)

	insertJob := func(jobID string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, 'coord', 'implementer', 'running', 'p', 'b', '2026-01-01T00:00:00Z')`, jobID, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "insert "+jobID, err)
	}
	settle := func(jobID, resID, cpID, at string) {
		t.Helper()
		_, err := sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, jobID)
		testutil.FailErr(t, "complete "+jobID, err)
		_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES (?, ?, 'complete', ?)`, resID, jobID, at)
		testutil.FailErr(t, "insert "+resID, err)
		_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = ?, checkpoint_id = ? WHERE job_id = ?`, at, cpID, jobID)
		testutil.FailErr(t, "settle "+jobID, err)
	}

	// Open base A.
	wA, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "w-a"}, workerrecords.WorkerSpec{Name: "alpha", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
	testutil.FailErr(t, "create A", err)
	insertJob("job-a1")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-a1"}, wA.WorkerID, workerrecords.RoundSpec{JobID: "job-a1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit A1", err)
	settle("job-a1", "res-a1", "cp-a1", "2026-01-01T00:01:00Z")

	// Stacked worker B: Round 1 unlanded (cp-b1), Round 2 rejected (cp-b2).
	wB, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "w-b"}, workerrecords.WorkerSpec{Name: "beta", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BaseResultID: "res-a1"})
	testutil.FailErr(t, "create B", err)
	cpCheck := fakeCheckpoints{"cp-a1": true, "cp-b1": true, "cp-b2": true}

	insertJob("job-b1")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b1"}, wB.WorkerID, workerrecords.RoundSpec{JobID: "job-b1", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit B1", err)
	f1, err := svc.FactsFor(ctx, fakeState{}, nil, cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B1", err)
	_, err = svc.Admit(ctx, workerlane.Request{Actor: actor, Op: workerrecords.Op{ID: "lane:job-b1"}, WorkerID: wB.WorkerID, Facts: f1})
	testutil.FailErr(t, "admit lane B1", err)
	settle("job-b1", "res-b1", "cp-b1", "2026-01-01T00:02:00Z")

	insertJob("job-b2")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b2"}, wB.WorkerID, workerrecords.RoundSpec{JobID: "job-b2", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit B2", err)
	settle("job-b2", "res-b2", "cp-b2", "2026-01-01T00:03:00Z")
	_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "rej-b2"}, "res-b2", workerrecords.Change{State: workerrecords.ChangeRejected})
	testutil.FailErr(t, "reject B2", err)

	// Round 3 resets to B's own unlanded Round 1 checkpoint (cp-b1), which still holds open base A.
	insertJob("job-b3")
	_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "admit-b3"}, wB.WorkerID, workerrecords.RoundSpec{JobID: "job-b3", ExecutionTarget: "local"})
	testutil.FailErr(t, "admit B3", err)
	f3, err := svc.FactsFor(ctx, fakeState{holds: "cp-b2"}, stackedResults("cp-b2"), cpCheck, actor, wB.WorkerID, workerlane.Assignment{Write: true})
	testutil.FailErr(t, "facts B3", err)
	b3, err := svc.Admit(ctx, workerlane.Request{Actor: actor, Op: workerrecords.Op{ID: "lane:job-b3"}, WorkerID: wB.WorkerID, Facts: f3})
	testutil.FailErr(t, "admit lane B3", err)
	if b3.Action != workerlane.ActionReset || ws.created[len(ws.created)-1].parent != "cp-b1" {
		t.Fatalf("B3 = %+v created=%+v, want ActionReset from cp-b1", b3, ws.created)
	}
	prep, ok, err := records.LatestPreparation(ctx, actor, wB.WorkerID)
	testutil.FailErr(t, "latest prep B3", err)
	if !ok || prep.BaseResultID != "res-a1" {
		t.Fatalf("LatestPreparation = %+v (ok=%v), want BaseResultID=res-a1", prep, ok)
	}
	if baseRes := baseResultOf(t, records, actor, "job-b3"); baseRes != "res-a1" {
		t.Fatalf("base of job-b3 = %q, want res-a1", baseRes)
	}
}

func TestUpgradedV10StackedStoreOpenParentAndChild(t *testing.T) {
	ctx := t.Context()
	// Three v1.0.x-style scenarios (parent has no checkpoint on worker_rounds):
	// (a) parent finished & open, child finished & open
	// (b) parent finished & open, child waiting
	// (c) parent finished without changes, child waiting (must run)
	for _, tc := range []struct {
		name           string
		parentPending  bool
		childFinished  bool
		wantStartWhile bool
	}{
		{name: "parent_open_child_finished_open", parentPending: true, childFinished: true, wantStartWhile: false},
		{name: "parent_open_child_waiting", parentPending: true, childFinished: false, wantStartWhile: false},
		{name: "parent_unchanged_child_waiting", parentPending: false, childFinished: false, wantStartWhile: true},
	} {
		for _, fate := range []string{"open", "rejected", "landed"} {
			t.Run(tc.name+"/"+fate, func(t *testing.T) {
				sqlDB := testdbfixture.Open(t, "store.db")
				testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
				records := workerrecords.New(sqlDB)
				actor := workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"}
				ws := &fakeWorkspaces{}
				svc := workerlane.New(ws, records)

				pMerge := "aborted"
				if tc.parentPending {
					pMerge = "pending"
				}
				cStatus, cMerge := "pending", ""
				if tc.childFinished {
					cStatus, cMerge = "complete", "pending"
				}
				_, err := sqlDB.ExecContext(ctx, `
					INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, scope_json, workspace_relpath, merge_status, result_json, prompt, brief, created_at)
					VALUES
						('job-p', ?, 'coord', 'implementer', 'running', '{"mode":"write"}', 'worker-branches/job-p', ?, '{"status":"complete","summary":"done"}', 'p', 'b', '2026-01-01T00:00:00Z'),
						('job-c', ?, 'coord', 'implementer', 'running', '{"mode":"write","base_overlay_id":"job-p"}', 'worker-branches/job-c', ?, NULL, 'p', 'b', '2026-01-01T00:00:01Z')`,
					testdbseed.DefaultProjectID, pMerge, testdbseed.DefaultProjectID, cMerge,
				)
				testutil.FailErr(t, "seed v1.0 jobs", err)

				wP, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "wp"}, workerrecords.WorkerSpec{Name: "parent", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite})
				testutil.FailErr(t, "create parent", err)
				_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "rp"}, wP.WorkerID, workerrecords.RoundSpec{JobID: "job-p", ExecutionTarget: "local"})
				testutil.FailErr(t, "admit parent", err)
				_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = 'job-p'`)
				testutil.FailErr(t, "complete parent job", err)
				_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_results (id, worker_job_id, status, created_at) VALUES ('res-p', 'job-p', 'complete', '2026-01-01T00:01:00Z')`)
				testutil.FailErr(t, "insert res-p", err)
				// Upgraded v1.0 parent round has settled_at with unknown checkpoint.
				_, err = sqlDB.ExecContext(ctx, `UPDATE worker_rounds SET settled_at = '2026-01-01T00:01:00Z', checkpoint_id = NULL, legacy_folder_holders = 1 WHERE job_id = 'job-p'`)
				testutil.FailErr(t, "settle parent without checkpoint", err)

				wC, err := records.CreateWorker(ctx, actor, workerrecords.Op{ID: "wc"}, workerrecords.WorkerSpec{Name: "child", AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, BaseResultID: "res-p"})
				testutil.FailErr(t, "create child", err)
				_, err = records.AdmitRound(ctx, actor, workerrecords.Op{ID: "rc"}, wC.WorkerID, workerrecords.RoundSpec{JobID: "job-c", ExecutionTarget: "local"})
				testutil.FailErr(t, "admit child", err)
				_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET status = ? WHERE id = 'job-c'`, cStatus)
				testutil.FailErr(t, "set child job status", err)

				switch fate {
				case "rejected":
					_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "rej-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeRejected})
					testutil.FailErr(t, "reject parent", err)
				case "landed":
					_, err = sqlDB.ExecContext(ctx, `INSERT INTO landed_changes (id, worker_job_id, canonical_path, created_at) VALUES ('lc-p', 'job-p', '/repo', '2026-01-01T00:02:00Z')`)
					testutil.FailErr(t, "insert landed_changes", err)
					_, err = records.SetChange(ctx, actor, workerrecords.Op{ID: "land-p"}, "res-p", workerrecords.Change{State: workerrecords.ChangeLanded, LandedChangeID: "lc-p"})
					testutil.FailErr(t, "land parent", err)
				}

				facts, err := svc.FactsFor(ctx, fakeState{}, nil, fakeCheckpoints{}, actor, wC.WorkerID, workerlane.Assignment{Write: true})
				if fate == "open" && !tc.wantStartWhile {
					if !errors.Is(err, workerlane.ErrStackedBaseUnavailable) {
						t.Fatalf("FactsFor(%s/%s) err = %v, want ErrStackedBaseUnavailable", tc.name, fate, err)
					}
					return
				}
				testutil.FailErr(t, "FactsFor "+tc.name+"/"+fate, err)
				b, err := svc.Admit(ctx, workerlane.Request{Actor: actor, Op: workerrecords.Op{ID: "lane:job-c"}, WorkerID: wC.WorkerID, Facts: facts})
				testutil.FailErr(t, "Admit "+tc.name+"/"+fate, err)
				if b.Root == "" {
					t.Fatalf("Admit(%s/%s) returned empty root", tc.name, fate)
				}
			})
		}
	}
}

func TestResultUnchangedProofAndContradictions(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		name       string
		status     string
		merge      string
		overlayID  string
		resultJSON string
		want       bool
		wantErr    bool
	}{
		{
			name:   "complete_aborted_with_report_is_unchanged",
			status: "complete", merge: "aborted", resultJSON: `{"status":"complete","summary":"no edits"}`,
			want: true,
		},
		{
			name:   "failed_aborted_is_never_unchanged",
			status: "failed", merge: "aborted", resultJSON: `{"status":"failed","summary":"err"}`,
			want: false,
		},
		{
			name:   "canceled_aborted_is_never_unchanged",
			status: "canceled", merge: "aborted", resultJSON: `{"status":"canceled","summary":"stopped"}`,
			want: false,
		},
		{
			name:   "complete_aborted_missing_report_is_not_proof",
			status: "complete", merge: "aborted", resultJSON: "",
			want: false,
		},
		{
			name:   "complete_aborted_null_report_is_not_proof",
			status: "complete", merge: "aborted", resultJSON: `null`,
		},
		{
			name:   "complete_aborted_incomplete_report_is_not_proof",
			status: "complete", merge: "aborted", resultJSON: `{"status":"failed"}`,
		},
		{
			name:   "complete_aborted_with_condensed_changes_is_contradictory",
			status: "complete", merge: "aborted", resultJSON: `{"status":"complete","change_report":{"changed":{"files":1}}}`,
			wantErr: true,
		},
		{
			name:   "complete_aborted_with_sealed_overlay_is_contradiction_error",
			status: "complete", merge: "aborted", overlayID: "ov-1", resultJSON: `{"status":"complete"}`,
			wantErr: true,
		},
		{
			name:   "complete_aborted_with_changed_paths_is_contradiction_error",
			status: "complete", merge: "aborted", resultJSON: `{"status":"complete","change_report":{"changed_paths":["a.go"]}}`,
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
			records := workerrecords.New(sqlDB)
			_, err := sqlDB.ExecContext(ctx, `
				INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, scope_json, merge_status, result_json, prompt, brief, created_at)
				VALUES ('job-u', ?, 'coord', 'implementer', ?, '{"mode":"write"}', ?, ?, 'p', 'b', '2026-01-01T00:00:00Z')`,
				testdbseed.DefaultProjectID, tc.status, tc.merge, tc.resultJSON,
			)
			testutil.FailErr(t, "seed job-u", err)
			if tc.overlayID != "" {
				_, err = sqlDB.ExecContext(ctx, `INSERT INTO worker_baselines (id, job_id, created_at) VALUES (?, 'job-u', '2026-01-01T00:00:00Z')`, tc.overlayID)
				testutil.FailErr(t, "seed baseline "+tc.overlayID, err)
				_, err = sqlDB.ExecContext(ctx, `UPDATE worker_jobs SET workspace_overlay_id = ? WHERE id = 'job-u'`, tc.overlayID)
				testutil.FailErr(t, "attach overlay "+tc.overlayID, err)
			}
			got, err := workerrecords.JobsOf(records).ResultUnchanged(ctx, "job-u")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ResultUnchanged(%s) = (%v, nil), want contradiction error", tc.name, got)
				}
				return
			}
			testutil.FailErr(t, "ResultUnchanged "+tc.name, err)
			if got != tc.want {
				t.Fatalf("ResultUnchanged(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

// stackedResults has the last checkpoint rejected and its parents still open.
func stackedResults(last string) *resultlineage.Lineage {
	results := []resultlineage.Result{{JobID: "job-a1", WorkerID: "a", CheckpointID: "cp-a1", Status: api.WorkerMergeStatusPending}}
	parents := map[string][]string{"cp-b1": {"cp-a1"}, "cp-b2": {"cp-b1"}}
	for _, id := range []string{"b1", "b2"} {
		r := resultlineage.Result{JobID: "job-" + id, WorkerID: "b", CheckpointID: "cp-" + id, Status: api.WorkerMergeStatusPending}
		if r.CheckpointID == last {
			r.Status = api.WorkerMergeStatusRejected
			results = append(results, r)
			break
		}
		results = append(results, r)
	}
	return resultlineage.New(results, func(id string) (resultlineage.Checkpoint, error) {
		return resultlineage.Checkpoint{Parents: parents[id]}, nil
	})
}

// baseResultOf names the result that the worker of a job builds on, if any.
func baseResultOf(t *testing.T, records *workerrecords.Store, actor workerrecords.Actor, jobID string) string {
	t.Helper()
	round, ok, err := records.RoundByJob(t.Context(), jobID)
	testutil.FailErr(t, "read the round of "+jobID, err)
	if !ok {
		return ""
	}
	dependencies, err := records.Dependencies(t.Context(), actor, round.WorkerID)
	testutil.FailErr(t, "read the base of "+jobID, err)
	for _, d := range dependencies {
		if d.BaseResultID != "" {
			return d.BaseResultID
		}
	}
	return ""
}
