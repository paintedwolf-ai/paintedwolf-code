package workertopology_test

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/lifecycle"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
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

func newCanceledRun(t *testing.T, unitCount int, configure ...func(*workflow.RunManager)) *canceledRun {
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
	for _, set := range configure {
		set(f.mgr)
	}
	f.run, err = f.mgr.Starts.StartHuman(t.Context(), sess.ID, api.StartWorkflowRunRequest{WorkflowID: "options", WorkflowVersion: "1.0.1"})
	testutil.FailErr(t, "start the run", err)
	f.gate = &runGate{policy: f.mgr.Policy}
	f.sql.SetWorkflowDomains(&worker.WorkflowDomains{Runs: f.gate, Tasks: allowWorkflow{}})
	f.rt = workertopology.New(f.records, f.queue, f.tasks)
	f.rt.Coordination = admissiontest.Allow()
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

func (f *canceledRun) stopSession() {
	f.t.Helper()
	testutil.FailErr(f.t, "stop the session", f.mgr.Controls.StopSession(f.t.Context(), f.run.SessionID, "stopped by a person"))
	run, err := f.mgr.Store.Runs.Get(f.t.Context(), f.run.ID)
	testutil.FailErr(f.t, "read the run", err)
	if run.Status != api.WorkflowRunStatusCanceled {
		f.t.Fatalf("run of a stopped session = %q, want canceled", run.Status)
	}
}

// exit leaves the workflow at the revision the person saw. A run that already
// ended is left alone, as it is for a person who looks again.
func (f *canceledRun) exit() {
	f.t.Helper()
	seen, err := f.mgr.Store.Runs.Get(f.t.Context(), f.run.ID)
	testutil.FailErr(f.t, "read the run", err)
	if seen.Status.IsTerminal() {
		f.cancel()
		return
	}
	left, err := f.mgr.Controls.Exit(f.t.Context(), f.run.SessionID, f.run.ID, seen.Revision, "left by a person")
	testutil.FailErr(f.t, "leave the workflow", err)
	if left == nil || left.Status != api.WorkflowRunStatusCanceled {
		f.t.Fatalf("run that was left = %+v, want it canceled", left)
	}
}

// eachEnd runs body once for each way a person ends a run.
func eachEnd(t *testing.T, body func(t *testing.T, end func(*canceledRun))) {
	t.Helper()
	t.Run("run canceled", func(t *testing.T) { body(t, (*canceledRun).cancel) })
	t.Run("session stopped", func(t *testing.T) { body(t, (*canceledRun).stopSession) })
	t.Run("workflow left", func(t *testing.T) { body(t, (*canceledRun).exit) })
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
	} else if !errors.Is(err, worker.ErrNoPendingJobs) {
		f.t.Errorf("ClaimNext after cancel = %v, want ErrNoPendingJobs", err)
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

// Wherever a dispatch is when a person ends its run, nothing of the run is left.
func TestEndOfARunBesideADispatchLeavesNothing(t *testing.T) {
	for _, moment := range []struct {
		name   string
		arrest func(f *canceledRun, end func())
	}{
		{"the run still took work", func(f *canceledRun, end func()) { f.gate.after = end }},
		{"admitting its round", func(f *canceledRun, end func()) {
			f.handle.beforeNextTx(end)
		}},
		{"dispatched", func(*canceledRun, func()) {}},
	} {
		t.Run(moment.name, func(t *testing.T) {
			eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
				f := newCanceledRun(t, 2)
				moment.arrest(f, func() { end(f) })
				_, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
				if moment.name == "dispatched" {
					testutil.FailErr(t, "dispatch", err)
					end(f)
				} else if err == nil {
					t.Error("the dispatch for a canceled run reports success")
				}
				f.requireNothingLeft()
				if _, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[1].ID); err == nil {
					t.Error("a canceled run still dispatches")
				}
				f.requireNothingLeft()
			})
		})
	}
}

// The dispatch asked before the end, and writes while the end cleans up.
func TestDispatchBetweenTheStepsOfACancelLeavesNothing(t *testing.T) {
	eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
		f := newCanceledRun(t, 1)
		asked, cleaning, dispatched := make(chan struct{}), make(chan struct{}), make(chan struct{})
		f.gate.after = func() { close(asked); <-cleaning }
		f.stop.between = func() { close(cleaning); <-dispatched }
		var dispatchErr error
		go func() {
			defer close(dispatched)
			_, dispatchErr = f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
		}()
		<-asked
		end(f)
		<-dispatched
		if !isEnded(dispatchErr) && !errors.Is(dispatchErr, workerrecords.ErrWorkerClosed) {
			t.Errorf("dispatch during the cancel = %v, want it refused because the run ended", dispatchErr)
		}
		f.requireNothingLeft()
	})
}

// The insert asks for itself: not every job gets a round that would be refused.
func TestEndedRunTakesNoJob(t *testing.T) {
	eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
		f := newCanceledRun(t, 1)
		f.gate.after = func() { end(f) }
		id, err := f.sql.Enqueue(t.Context(), api.WorkerTask{
			ParentSessionID: f.run.SessionID, ProjectID: testdbseed.DefaultProjectID, WorkflowRunID: f.run.ID,
			AgentType: "path-explorer", Prompt: "Explore", Brief: "Explore", Files: []string{"**/*"}, Scope: &api.TaskScope{Mode: api.TaskScopeModeRead, Paths: []string{"**/*"}}, WorkspacePath: t.TempDir(),
		})
		if !isEnded(err) {
			t.Errorf("job %q for an ended run = %v, want it refused as ended", id, err)
		}
		f.requireNothingLeft()
	})
}

// A run can end while the units of its batch are being created or planned again.
func TestEndedRunTakesNoWorkers(t *testing.T) {
	eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
		f := newCanceledRun(t, 1)
		actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
		spec := workerrecords.WorkerSpec{AgentType: "path-explorer", ScopeMode: workerrecords.ScopeRead, Charter: api.WorkerTaskCharter{Goal: "Explore"}}
		planned, err := f.records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "plan"}, spec)
		testutil.FailErr(t, "plan a worker", err)
		end(f)
		if _, _, err := f.createBatch(2); !isEnded(err) {
			t.Errorf("new workers for a canceled run = %v, want it refused as ended", err)
		}
		spec.WorkflowRunID = f.run.ID
		if _, err := f.records.UpdatePlanned(t.Context(), actor, workerrecords.Op{ID: "move"}, planned.WorkerID, spec, nil); !isEnded(err) {
			t.Errorf("moving a worker to a canceled run = %v, want it refused as ended", err)
		}
		f.requireNothingLeft()
	})
}

// A worker that already did a round stays when its run ends, and starts no other.
func TestEndedRunTakesNoFurtherRound(t *testing.T) {
	eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
		f := newCanceledRun(t, 1)
		unit, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
		testutil.FailErr(t, "dispatch", err)
		testdbseed.InsertChildSession(t, f.sqlDB, "exploring", f.run.SessionID)
		testutil.FailErr(t, "bind the child", f.sql.SetChildSessionID(t.Context(), unit.JobID, "exploring"))
		claimed, err := f.sql.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim", err)
		won, err := f.sql.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "usable"})
		if err != nil || !won {
			t.Fatalf("complete = %v, %v", won, err)
		}
		next, err := f.sql.Enqueue(t.Context(), api.WorkerTask{
			ParentSessionID: f.run.SessionID, ProjectID: testdbseed.DefaultProjectID, AgentType: "path-explorer", Prompt: "Explore more", Brief: "more",
			WorkflowRunID: f.run.ID, WorkflowPhase: f.run.CurrentPhase, WorkflowWorkID: "probe-0", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue the next round", err)
		end(f)
		actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
		target := string(api.ExecutionTargetLocal)
		if _, err := f.records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit"}, f.units[0].WorkerID, workerrecords.RoundSpec{JobID: next, ExecutionTarget: target}); !isEnded(err) {
			t.Errorf("a round of a canceled run = %v, want it refused as ended", err)
		}
		if _, err := f.records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "start"}, f.units[0].WorkerID, workerrecords.RoundSpec{JobID: next, ExecutionTarget: target, Instruction: "Explore more"}); !isEnded(err) {
			t.Errorf("an instruction for a canceled run = %v, want it refused as ended", err)
		}
		f.requireNothingLeft()
	})
}

func isEnded(err error) bool {
	ended, ok := runstate.IsNotRunnable(err)
	return ok && ended.Status.IsTerminal()
}

// An end whose cleanup failed is finished by whoever comes next: the person
// again, or a restarted host. What never started ends with the run itself.
func TestFailedCleanupOfACanceledRunIsFinished(t *testing.T) {
	eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
		for _, next := range []struct {
			name string
			do   func(f *canceledRun)
		}{
			{"by the person", end},
			{"by a restarted host", func(f *canceledRun) {
				testutil.FailErr(f.t, "recover", f.mgr.Controls.Cleanup.Recover(f.t.Context()))
			}},
		} {
			t.Run(next.name, func(t *testing.T) {
				f := newCanceledRun(t, 2)
				_, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
				testutil.FailErr(t, "dispatch", err)
				f.stop.broken = errors.New("store unavailable")
				end(f)
				if claimed, err := f.sql.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal}); !errors.Is(err, worker.ErrNoPendingJobs) {
					t.Errorf("claim before the cleanup was finished = %+v, %v; want no pending job", claimed, err)
				}
				if unit, err := f.rt.GetUnit(t.Context(), f.batch.ID, f.units[1].ID); err != nil || unit.Status != api.LegStatusCanceled {
					t.Errorf("planned unit before the cleanup = %+v, %v; want it canceled with the run", unit, err)
				}
				f.stop.broken = nil
				next.do(f)
				f.requireNothingLeft()
			})
		}
	})
}

// A paused run has not ended: it still takes workers.
func TestPausedRunStillTakesWorkers(t *testing.T) {
	f := newCanceledRun(t, 1)
	paused, err := f.mgr.Controls.Pause(t.Context(), f.run.ID, "paused by a person")
	testutil.FailErr(t, "pause", err)
	if paused.Status != api.WorkflowRunStatusPaused {
		t.Fatalf("run = %q, want paused", paused.Status)
	}
	actor := workerrecords.Actor{SessionID: f.run.SessionID, Role: workerrecords.RoleCoordinator, PrincipalID: f.run.SessionID}
	_, err = f.records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "late"}, workerrecords.WorkerSpec{
		AgentType: "path-explorer", ScopeMode: workerrecords.ScopeRead, WorkflowRunID: f.run.ID, Charter: api.WorkerTaskCharter{Goal: "Explore"},
	})
	testutil.FailErr(t, "a worker for a paused run", err)
}

// What a unit reached before its run was canceled stays what it reached.
func TestCancelOfARunKeepsWhatEndedBefore(t *testing.T) {
	f := newCanceledRun(t, 2)
	_, err := workertopologytest.DispatchAndSettle(t.Context(), f.rt, f.sql, f.tasks, f.batch.ID, f.units[0].ID, api.WorkerResult{
		Status:           "complete",
		Summary:          "usable",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatusComplete},
	})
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
	f.askForADecision()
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
	eachEnd(t, func(t *testing.T, end func(*canceledRun)) {
		f := newCanceledRun(t, 1)
		end(f)
		before, err := f.mgr.Store.Runs.GetScaffoldVars(t.Context(), f.run.ID)
		testutil.FailErr(t, "read the run", err)
		if err := f.mgr.Phases.RecordTopologyStages(t.Context(), f.run.ID, map[string]string{orchestration.TopologyBindStagePack: "half a result"}, map[string][]string{orchestration.TopologyBindStagePack: {f.units[0].ID}}, ""); !isEnded(err) {
			t.Errorf("a stage result for a canceled run = %v, want it refused as ended", err)
		}
		after, err := f.mgr.Store.Runs.GetScaffoldVars(t.Context(), f.run.ID)
		testutil.FailErr(t, "read the run", err)
		if !reflect.DeepEqual(before, after) {
			t.Errorf("the canceled run changed from %v to %v", before, after)
		}
	})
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

// readRuns lets another write to the run come right after a stop has read it.
type readRuns struct {
	lifecycle.RunReader
	after func(*api.WorkflowRun)
}

func (r *readRuns) ActiveBySession(ctx context.Context, sessionID string) (*api.WorkflowRun, error) {
	run, err := r.RunReader.ActiveBySession(ctx, sessionID)
	if after := r.after; after != nil && run != nil {
		r.after = nil
		after(run)
	}
	return run, err
}

// A run can change between the stop reading it and ending it.
func TestStopOfASessionEndsARunThatChangedMeanwhile(t *testing.T) {
	f := newCanceledRun(t, 1)
	f.mgr.Controls.Runs = &readRuns{RunReader: f.mgr.Controls.Runs, after: func(read *api.WorkflowRun) {
		testutil.FailErr(t, "write between", f.mgr.Phases.RecordTopologyStages(t.Context(), read.ID, map[string]string{orchestration.TopologyBindStagePack: "a result"}, map[string][]string{orchestration.TopologyBindStagePack: {f.units[0].ID}}, ""))
		written, err := f.mgr.Store.Runs.Get(t.Context(), read.ID)
		testutil.FailErr(t, "read the run", err)
		if written.Revision == read.Revision {
			t.Fatalf("the write left the run at revision %d", read.Revision)
		}
	}}
	f.stopSession()
	f.requireNothingLeft()
}
