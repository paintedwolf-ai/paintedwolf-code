package workertopology_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/workflowtest"
	"github.com/lycaon/lycaon/pkg/api"
)

// runGate asks the workflow whether a run takes work, and can act once after the answer.
type runGate struct {
	policy interface {
		AssertRunnable(ctx context.Context, runID string) error
	}
	mu    sync.Mutex
	after func()
}

func (g *runGate) AssertRunnable(ctx context.Context, runID string) error {
	err := g.policy.AssertRunnable(ctx, runID)
	g.mu.Lock()
	after := g.after
	g.after = nil
	g.mu.Unlock()
	if after != nil {
		after()
	}
	return err
}

// failingStop fails the cleanup of a canceled run while broken is set.
type failingStop struct {
	*worker.RunStopService
	broken error
	// between runs once, after the jobs of the run are canceled and before its planned workers are withdrawn.
	between func()
}

func (s *failingStop) CancelWorkersByRunID(ctx context.Context, runID, reason string) error {
	if s.broken != nil {
		return s.broken
	}
	return s.RunStopService.CancelWorkersByRunID(ctx, runID, reason)
}

func (s *failingStop) WithdrawPlannedWorkersByRunID(ctx context.Context, runID string) error {
	if s.broken != nil {
		return s.broken
	}
	if between := s.between; between != nil {
		s.between = nil
		between()
	}
	return s.RunStopService.WithdrawPlannedWorkersByRunID(ctx, runID)
}

// canceledRun is a batch of a running workflow on the production stores, ended the way a person ends it.
type canceledRun struct {
	t       *testing.T
	sqlDB   *db.Store
	handle  *recordsHandle
	records *workerrecords.Store
	sql     *worker.SQLQueue
	queue   *interceptQueue
	tasks   worker.WorkerTasks
	gate    *runGate
	stop    *failingStop
	mgr     *workflow.RunManager
	run     *api.WorkflowRun
	rt      *workertopology.Runtime
	batch   *orchestration.TopologyBatch
	units   []orchestration.TopologyUnit
}

func newCanceledRun(t *testing.T, unitCount int) *canceledRun {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "topology.db")
	projectDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, projectDir)
	sessions := store.NewSQL(sqlDB)
	sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild, ProjectID: testdbseed.DefaultProjectID}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	f := &canceledRun{t: t, sqlDB: sqlDB, handle: &recordsHandle{Handle: sqlDB}}
	f.records = workerrecords.New(f.handle)
	services := worker.NewSQLServices(sqlDB, 8)
	f.sql, f.tasks = services.Queue, services.Tasks
	f.queue = &interceptQueue{WorkerQueue: f.sql}
	f.manager(sessions, projectDir)
	f.run, err = f.mgr.Starts.StartHuman(t.Context(), sess.ID, api.StartWorkflowRunRequest{WorkflowID: "options", WorkflowVersion: "1.0.1"})
	testutil.FailErr(t, "start the run", err)
	f.gate = &runGate{policy: f.mgr.Policy}
	f.sql.SetWorkflowDomains(&worker.WorkflowDomains{Runs: f.gate, Tasks: allowWorkflow{}})
	f.rt = workertopology.New(f.records, f.queue, f.tasks)
	f.batch, f.units, err = f.createBatch(unitCount)
	testutil.FailErr(t, "CreateBatch", err)
	return f
}

func (f *canceledRun) manager(sessions *store.Repositories, projectDir string) {
	f.t.Helper()
	manifests, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(f.t, "read the workflows", err)
	f.mgr = workflow.NewManager(workflowpersistence.New(f.sqlDB), sessions, manifests, nil)
	workflowtest.WireBlueprintDeps(f.mgr, projectDir)
	f.stop = &failingStop{RunStopService: &worker.RunStopService{Queue: f.queue, Tasks: f.tasks, Records: f.records}}
	f.mgr.Controls.Cleanup.Workers = f.stop
}

func (f *canceledRun) createBatch(unitCount int) (*orchestration.TopologyBatch, []orchestration.TopologyUnit, error) {
	planned := make([]orchestration.TopologyUnit, unitCount)
	for i := range planned {
		planned[i] = orchestration.TopologyUnit{WorkID: "probe-" + string(rune('0'+i)), AgentType: "path-explorer", Prompt: "Explore", Phase: f.run.CurrentPhase}
	}
	return f.rt.CreateBatch(f.t.Context(), orchestration.TopologyBatch{
		SessionID: f.run.SessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.t.TempDir(),
		WorkflowRunID: f.run.ID, Pattern: orchestration.TopologyPack,
	}, planned)
}

func (f *canceledRun) cancel() {
	f.t.Helper()
	run, err := f.mgr.Controls.Cancel(f.t.Context(), f.run.ID, "stopped by a person")
	testutil.FailErr(f.t, "cancel the run", err)
	if run.Status != api.WorkflowRunStatusCanceled {
		f.t.Fatalf("run = %q, want canceled", run.Status)
	}
}

// requireNothingLeft checks that no job of the run can still run or be claimed,
// and that none of its workers waits for a round that will never come.
func (f *canceledRun) requireNothingLeft() {
	f.t.Helper()
	ctx := f.t.Context()
	open, err := f.tasks.ListByWorkflowRunID(ctx, f.run.ID, api.WorkerStatusPending, api.WorkerStatusHeld, api.WorkerStatusRunning, api.WorkerStatusWaiting)
	testutil.FailErr(f.t, "list the jobs of the run", err)
	for _, task := range open {
		f.t.Errorf("job %s of %q is still %s", task.ID, task.WorkflowWorkID, task.Status)
	}
	claimed, err := f.sql.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	if err == nil {
		f.t.Errorf("job %s of a canceled run was claimed", claimed.ID)
	}
	workers, err := f.records.ByWorkflowRun(ctx, f.run.ID)
	testutil.FailErr(f.t, "list the workers of the run", err)
	for _, w := range workers {
		actor := workerrecords.Actor{SessionID: w.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: w.SessionID}
		rounds, err := f.records.Rounds(ctx, actor, w.ID)
		testutil.FailErr(f.t, "read the rounds", err)
		if len(rounds) == 0 && w.ClosedAt == "" {
			f.t.Errorf("worker of %q has no round and is still open", w.WorkflowWorkID)
		}
		for _, round := range rounds {
			if round.SettledAt == "" {
				f.t.Errorf("round %d of %q is not settled", round.Ordinal, w.WorkflowWorkID)
			}
		}
	}
}

// Wherever a dispatch is when a person cancels its run, nothing of the run is left.
func TestCancelOfARunBesideADispatchLeavesNothing(t *testing.T) {
	for _, moment := range []struct {
		name   string
		arrest func(f *canceledRun)
	}{
		{"the run still took work", func(f *canceledRun) { f.gate.after = f.cancel }},
		{"enqueued", func(f *canceledRun) {
			f.queue.set(func(q *interceptQueue) { q.onAfterEnqueue = func(api.WorkerTask) { f.cancel() } })
		}},
		{"admitting its round", func(f *canceledRun) {
			f.queue.set(func(q *interceptQueue) {
				q.onAfterEnqueue = func(api.WorkerTask) { f.handle.beforeNextTx(f.cancel) }
			})
		}},
		{"releasing its job", func(f *canceledRun) {
			f.queue.set(func(q *interceptQueue) { q.onBeforeRel = func() error { f.cancel(); return nil } })
		}},
		{"released", func(f *canceledRun) {}},
	} {
		t.Run(moment.name, func(t *testing.T) {
			f := newCanceledRun(t, 2)
			moment.arrest(f)
			_, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
			if moment.name == "released" {
				testutil.FailErr(t, "dispatch", err)
				f.cancel()
			} else if err == nil && moment.name != "releasing its job" {
				t.Error("the dispatch for a canceled run reports success")
			}
			f.requireNothingLeft()
			if _, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[1].ID); err == nil {
				t.Error("a canceled run still dispatches")
			}
			f.requireNothingLeft()
		})
	}
}

// The dispatch asked before the cancel, and writes while the cancel cleans up.
func TestDispatchBetweenTheStepsOfACancelLeavesNothing(t *testing.T) {
	f := newCanceledRun(t, 1)
	asked, cleaning, dispatched := make(chan struct{}), make(chan struct{}), make(chan struct{})
	f.gate.after = func() { close(asked); <-cleaning }
	f.stop.between = func() { close(cleaning); <-dispatched }
	go func() {
		defer close(dispatched)
		_, _ = f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
	}()
	<-asked
	f.cancel()
	f.requireNothingLeft()
}

// A run can be canceled while the units of its batch are being created.
func TestCanceledRunTakesNoNewWorkers(t *testing.T) {
	f := newCanceledRun(t, 1)
	f.cancel()
	if _, _, err := f.createBatch(2); err == nil {
		t.Error("a canceled run took new workers")
	}
	f.requireNothingLeft()
}

// A cancel whose cleanup failed is finished by whoever comes next: the person
// again, a restarted host, or the end of another run.
func TestFailedCleanupOfACanceledRunIsFinished(t *testing.T) {
	for _, next := range []struct {
		name string
		do   func(f *canceledRun)
	}{
		{"canceled again", (*canceledRun).cancel},
		{"restarted", func(f *canceledRun) {
			testutil.FailErr(f.t, "recover", f.mgr.Controls.Cleanup.Recover(f.t.Context()))
		}},
	} {
		t.Run(next.name, func(t *testing.T) {
			f := newCanceledRun(t, 2)
			_, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
			testutil.FailErr(t, "dispatch", err)
			f.stop.broken = errors.New("store unavailable")
			f.cancel()
			if claimed, err := f.sql.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal}); err == nil {
				t.Errorf("job %s was claimed before the cleanup was finished", claimed.ID)
			}
			f.stop.broken = nil
			next.do(f)
			f.requireNothingLeft()
		})
	}
}

// What a unit reached before its run was canceled stays what it reached.
func TestCancelOfARunKeepsWhatEndedBefore(t *testing.T) {
	f := newCanceledRun(t, 2)
	_, err := workertopologytest.DispatchAndSettle(t.Context(), f.rt, f.sql, f.tasks, f.batch.ID, f.units[0].ID, api.WorkerResult{Status: "complete", Summary: "usable"})
	testutil.FailErr(t, "settle a unit", err)
	f.cancel()
	f.requireNothingLeft()
	for name, rt := range map[string]*workertopology.Runtime{"this host": f.rt, "a restarted host": workertopology.New(f.records, f.sql, f.tasks)} {
		statuses, err := rt.WorkflowWorkStatuses(t.Context(), f.run.ID)
		testutil.FailErr(t, "read the units", err)
		if statuses["probe-0"] != api.LegStatusComplete || statuses["probe-1"] != api.LegStatusCanceled {
			t.Errorf("%s: units = %v, want the first complete and the second canceled", name, statuses)
		}
	}
}

// A worker that waits for a person's decision ends with its run, and the decision goes.
func TestCancelOfARunEndsAWorkerThatWaitsForADecision(t *testing.T) {
	f := newCanceledRun(t, 1)
	unit, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
	testutil.FailErr(t, "dispatch", err)
	testdbseed.InsertChildSession(t, f.sqlDB, "asking", f.run.SessionID)
	testutil.FailErr(t, "bind the child", f.sql.SetChildSessionID(t.Context(), unit.JobID, "asking"))
	testutil.FailErr(t, "ask", sessiondecisions.NewSQL(f.sqlDB).Put(t.Context(), api.WorkerDecisionRequest{
		WorkerID: unit.JobID, ChildSessionID: "asking", Question: "Which one?", Options: []string{"one", "two"},
	}))
	claimed, err := f.sql.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim", err)
	won, err := f.sql.Complete(t.Context(), claimed, api.WorkerResult{Status: string(api.WorkerSummaryStatusNeedsDecision), Summary: "which one"})
	if err != nil || !won {
		t.Fatalf("suspend = %v, %v", won, err)
	}
	if waiting, err := f.rt.GetUnit(t.Context(), f.batch.ID, unit.ID); err != nil || waiting.Status.IsTerminal() {
		t.Fatalf("unit that waits for a decision = %+v, %v; want it open", waiting, err)
	}
	f.cancel()
	f.requireNothingLeft()
	var decisions int
	testutil.FailErr(t, "count decisions", f.sqlDB.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM worker_decisions`).Scan(&decisions))
	if decisions != 0 {
		t.Errorf("%d decisions are left for a canceled run", decisions)
	}
}

// A pack whose run was canceled half way must not store the half it has as the result.
func TestCanceledRunTakesNoStageResult(t *testing.T) {
	f := newCanceledRun(t, 1)
	f.cancel()
	before, err := f.mgr.Store.Runs.GetScaffoldVars(t.Context(), f.run.ID)
	testutil.FailErr(t, "read the run", err)
	if err := f.mgr.Phases.MarkTopologyStageComplete(t.Context(), f.run.ID, orchestration.TopologyBindStagePack, "half a result", ""); err == nil {
		t.Error("a canceled run took a stage result")
	}
	after, err := f.mgr.Store.Runs.GetScaffoldVars(t.Context(), f.run.ID)
	testutil.FailErr(t, "read the run", err)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("the canceled run changed from %v to %v", before, after)
	}
}

// A cancel is one write: when a part of it fails, the run and its jobs go on.
func TestCancelThatCannotBeWrittenCancelsNothing(t *testing.T) {
	f := newCanceledRun(t, 1)
	unit, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
	testutil.FailErr(t, "dispatch", err)
	_, err = f.sqlDB.ExecContext(t.Context(), `CREATE TRIGGER refuse_cleanup BEFORE INSERT ON workflow_teardown_operations BEGIN SELECT RAISE(ABORT, 'store unavailable'); END`)
	testutil.FailErr(t, "break the write", err)
	if _, err := f.mgr.Controls.Cancel(t.Context(), f.run.ID, "stopped by a person"); err == nil {
		t.Fatal("a cancel that was not written reports success")
	}
	if err := f.mgr.Policy.AssertRunnable(t.Context(), f.run.ID); err != nil {
		t.Errorf("the run after a failed cancel: %v", err)
	}
	claimed, err := f.sql.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
	if err != nil || claimed.ID != unit.JobID {
		t.Fatalf("claim after a failed cancel = %+v, %v; want the job", claimed, err)
	}
	_, err = f.sqlDB.ExecContext(t.Context(), `DROP TRIGGER refuse_cleanup`)
	testutil.FailErr(t, "repair the write", err)
	f.cancel()
	f.requireNothingLeft()
}
