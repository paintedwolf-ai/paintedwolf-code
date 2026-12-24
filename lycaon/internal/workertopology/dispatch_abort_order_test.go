package workertopology_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

type interceptQueue struct {
	worker.WorkerQueue

	mu               sync.Mutex
	onAfterEnqueue   func(ctx context.Context, task api.WorkerTask, jobID string)
	onBeforeRel      func(ctx context.Context, jobID string) error
	onBeforeCancel   func(ctx context.Context, jobID string) error
	onAfterCancel    func(ctx context.Context, jobID string)
	onAfterCancelErr func(ctx context.Context, jobID string, won bool) error
	enqueuedJobs     []string
}

func (q *interceptQueue) Enqueue(ctx context.Context, task api.WorkerTask) (string, error) {
	jobID, err := q.WorkerQueue.Enqueue(ctx, task)
	if err != nil {
		return "", err
	}
	q.mu.Lock()
	q.enqueuedJobs = append(q.enqueuedJobs, jobID)
	hook := q.onAfterEnqueue
	q.mu.Unlock()
	if hook != nil {
		hook(ctx, task, jobID)
	}
	return jobID, nil
}

func (q *interceptQueue) ReleaseAdmitted(ctx context.Context, jobID string) error {
	q.mu.Lock()
	hook := q.onBeforeRel
	q.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, jobID); err != nil {
			return err
		}
	}
	return q.WorkerQueue.ReleaseAdmitted(ctx, jobID)
}

func (q *interceptQueue) Cancel(ctx context.Context, jobID string, result *api.WorkerResult) error {
	_, err := q.CancelTransition(ctx, jobID, result)
	return err
}

func (q *interceptQueue) CancelTransition(ctx context.Context, jobID string, result *api.WorkerResult) (bool, error) {
	q.mu.Lock()
	before := q.onBeforeCancel
	after := q.onAfterCancel
	afterErr := q.onAfterCancelErr
	q.mu.Unlock()
	if before != nil {
		if err := before(ctx, jobID); err != nil {
			return false, err
		}
	}
	won, err := q.WorkerQueue.CancelTransition(ctx, jobID, result)
	if err != nil {
		return false, err
	}
	if after != nil {
		after(ctx, jobID)
	}
	if afterErr != nil {
		if injErr := afterErr(ctx, jobID, won); injErr != nil {
			return false, injErr
		}
	}
	return won, nil
}

func (q *interceptQueue) enqueuedCount() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.enqueuedJobs)
}

func (q *interceptQueue) lastEnqueuedJob() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.enqueuedJobs) == 0 {
		return ""
	}
	return q.enqueuedJobs[len(q.enqueuedJobs)-1]
}

func newProductionTopologyFixture(t *testing.T, name, sessionID, wfRunID string) (*workerrecords.Store, *worker.SQLQueue, *worker.TaskReads, *interceptQueue, *workertopology.Runtime) {
	t.Helper()
	return newProductionTopologyFixtureOn(t, testdbfixture.Open(t, name+".db"), sessionID, wfRunID)
}

func newProductionTopologyFixtureOn(t *testing.T, sqlDB *db.Store, sessionID, wfRunID string) (*workerrecords.Store, *worker.SQLQueue, *worker.TaskReads, *interceptQueue, *workertopology.Runtime) {
	t.Helper()
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	if wfRunID != "" {
		insertWorkflowRun(t, sqlDB, wfRunID, sessionID)
	}
	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 8)
	sqlQueue, tasks := services.Queue, services.Tasks
	sqlQueue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	iq := &interceptQueue{WorkerQueue: sqlQueue}
	rt := workertopology.New(records, iq, tasks)
	return records, sqlQueue, tasks, iq, rt
}

func TestRuntimeAbortDuringEnqueueCancelsJobAndSettlesRound(t *testing.T) {
	const sessionID = "coord-abort-enqueue"
	const wfRunID = "wf-abort-enqueue"
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixture(t, "abort-enqueue", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	enqueued := make(chan string, 1)
	releaseEnqueue := make(chan struct{})
	iq.onAfterEnqueue = func(_ context.Context, _ api.WorkerTask, jobID string) {
		enqueued <- jobID
		<-releaseEnqueue
	}
	abortWaiting := make(chan struct{}, 1)
	workertopology.SetOnAbortWaitingForTest(rt, func(string) {
		abortWaiting <- struct{}{}
	})

	dispatchDone := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
		dispatchDone <- dErr
	}()

	jobID := <-enqueued
	abortDone := make(chan error, 1)
	go func() {
		abortDone <- rt.AbortBatch(ctx, batch.ID, "human_abort")
	}()

	<-abortWaiting
	close(releaseEnqueue)

	dErr := <-dispatchDone
	if !errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit err = %v, want ErrTopologyBatchAborted", dErr)
	}
	testutil.FailErr(t, "AbortBatch", <-abortDone)

	// Held job must be durably canceled (no orphaned held job).
	task, ok := tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("held job %s = (%v, %+v), want canceled", jobID, ok, task)
	}
	// The job was admitted before the abort was seen, so its round settles with it.
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[0].WorkerID)
	testutil.FailErr(t, "Rounds", err)
	if len(rounds) != 1 || rounds[0].JobID != jobID || rounds[0].SettledAt == "" {
		t.Fatalf("rounds = %+v, want the settled round of job %s", rounds, jobID)
	}

	// Cold reload projects durable canceled terminal evidence.
	cold := workertopology.New(records, sqlQueue, tasks)
	reloadedID, ok, err := cold.BatchByWorkflowRun(ctx, wfRunID)
	testutil.FailErr(t, "cold BatchByWorkflowRun", err)
	if !ok {
		t.Fatal("missing reloaded batch")
	}
	reloadedUnits, err := cold.ListUnits(ctx, reloadedID)
	testutil.FailErr(t, "cold ListUnits", err)
	if len(reloadedUnits) != 1 || reloadedUnits[0].Status != api.LegStatusCanceled {
		t.Fatalf("reloadedUnits = %+v, want canceled", reloadedUnits)
	}
}

// An abort that begins during a dispatch reaches the job once its round is
// recorded. The round never runs, also when the host stops before it could
// cancel the job, and the worker takes its next round.
func TestRuntimeAbortedDispatchNeverRunsAndLeavesItsWorkerUsable(t *testing.T) {
	for name, stopsBeforeCancel := range map[string]bool{"canceled before the restart": false, "stopped before the cancel": true} {
		t.Run(name, func(t *testing.T) {
			const sessionID, wfRunID = "coord-abort-restart", "wf-abort-restart"
			sqlDB := testdbfixture.Open(t, "abort-restart.db")
			records, _, _, iq, rt := newProductionTopologyFixtureOn(t, sqlDB, sessionID, wfRunID)
			ctx := t.Context()
			workspace := t.TempDir()
			batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
				SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: workspace, WorkflowRunID: wfRunID, Pattern: orchestration.TopologyFanOut,
			}, []orchestration.TopologyUnit{{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore", Phase: "triage"}})
			testutil.FailErr(t, "CreateBatch", err)

			enqueued, release, abortWaiting := make(chan string, 1), make(chan struct{}), make(chan struct{}, 1)
			iq.onAfterEnqueue = func(_ context.Context, _ api.WorkerTask, jobID string) {
				enqueued <- jobID
				<-release
			}
			if stopsBeforeCancel {
				iq.onBeforeCancel = func(context.Context, string) error { return errors.New("host stopped") }
			}
			workertopology.SetOnAbortWaitingForTest(rt, func(string) { abortWaiting <- struct{}{} })
			dispatched, aborted := make(chan error, 1), make(chan error, 1)
			go func() {
				_, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
				dispatched <- err
			}()
			jobID := <-enqueued
			go func() { aborted <- rt.AbortBatch(ctx, batch.ID, "human_abort") }()
			<-abortWaiting
			close(release)
			if err := <-dispatched; err == nil {
				t.Fatal("dispatched a unit of an aborting batch")
			}
			if err := <-aborted; (err != nil) != stopsBeforeCancel {
				t.Fatalf("AbortBatch err = %v, want an error only when the host stops", err)
			}

			restarted := worker.NewSQLServices(sqlDB, 8)
			restarted.Queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
			claim := func() *api.WorkerTask {
				t.Helper()
				_, err := restarted.Queue.RecoverExpiredClaims(ctx)
				testutil.FailErr(t, "recover claims", err)
				_, err = restarted.Queue.ResumeReadyWaits(ctx)
				testutil.FailErr(t, "resume waits", err)
				task, err := restarted.Queue.ClaimNext(ctx, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "restarted", ExecutionTarget: api.ExecutionTargetLocal})
				testutil.FailErr(t, "claim", err)
				return task
			}
			if task := claim(); task != nil {
				t.Fatalf("restarted host claimed %s of an aborted batch", task.ID)
			}
			host := workertopology.New(records, restarted.Queue, restarted.Tasks)
			batchID, found, err := host.BatchByWorkflowRun(ctx, wfRunID)
			testutil.FailErr(t, "restore batch", err)
			if !found {
				t.Fatal("restarted host lost the batch")
			}
			testutil.FailErr(t, "abort again", host.AbortBatch(ctx, batchID, "human_abort"))
			testutil.FailErr(t, "late release", restarted.Queue.ReleaseAdmitted(ctx, jobID))
			if task := claim(); task != nil {
				t.Fatalf("restarted host claimed %s after the abort", task.ID)
			}

			actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
			recorded, err := records.Worker(ctx, actor, units[0].WorkerID)
			testutil.FailErr(t, "read worker", err)
			ops := &workerops.Service{
				Reader:  workerops.Reader{Records: records, Jobs: restarted.Tasks, Decisions: noDecisions{}},
				Release: restarted.Queue.ReleaseAdmitted,
			}
			sent, err := ops.Instruct(ctx, actor, workerrecords.Op{ID: "instruct-after-abort"}, workerops.Instruction{
				Worker: recorded.Name, Instructions: "Explore the tests instead", RoundCheck: workerops.RoundCheckExact, ExpectedRound: 1,
			}, func(ctx context.Context, job workerops.RoundJob) (string, string, error) {
				id, err := restarted.Queue.Enqueue(ctx, api.WorkerTask{
					ParentSessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, AgentType: job.Worker.AgentType, Brief: job.Instructions, Prompt: job.Instructions,
					Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, WorkspacePath: workspace, SpawnReason: api.SpawnReasonHumanRequest,
					Status: api.WorkerStatusHeld, ExecutionTarget: api.ExecutionTargetLocal,
				})
				return id, string(api.ExecutionTargetLocal), err
			})
			testutil.FailErr(t, "instruct the worker of the aborted unit", err)
			if task := claim(); task == nil || task.ID != sent.JobID || task.ID == jobID {
				t.Fatalf("claimed %+v, want the worker's new job %s", task, sent.JobID)
			}
		})
	}
}

type noDecisions struct{}

func (noDecisions) Get(context.Context, string) (api.WorkerDecisionRequest, bool, error) {
	return api.WorkerDecisionRequest{}, false, nil
}

func TestRuntimeAbortDuringAdmittedReleaseCancelsJobAndSettlesRound(t *testing.T) {
	const sessionID = "coord-abort-release"
	const wfRunID = "wf-abort-release"
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixture(t, "abort-release", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	releasing := make(chan string, 1)
	releaseHook := make(chan struct{})
	iq.onBeforeRel = func(_ context.Context, jobID string) error {
		releasing <- jobID
		<-releaseHook
		return nil
	}
	abortWaiting := make(chan struct{}, 1)
	workertopology.SetOnAbortWaitingForTest(rt, func(string) {
		abortWaiting <- struct{}{}
	})

	dispatchDone := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
		dispatchDone <- dErr
	}()

	jobID := <-releasing
	abortDone := make(chan error, 1)
	go func() {
		abortDone <- rt.AbortBatch(ctx, batch.ID, "human_abort")
	}()

	<-abortWaiting
	close(releaseHook)

	testutil.FailErr(t, "DispatchUnit", <-dispatchDone)
	testutil.FailErr(t, "AbortBatch", <-abortDone)

	// Job must be canceled and its admitted round durably settled.
	task, ok := tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("job %s = (%v, %+v), want canceled", jobID, ok, task)
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[0].WorkerID)
	testutil.FailErr(t, "Rounds", err)
	if len(rounds) != 1 || rounds[0].SettledAt == "" {
		t.Fatalf("rounds = %+v, want 1 settled round", rounds)
	}

	// Cold reload projects durable canceled terminal evidence.
	cold := workertopology.New(records, sqlQueue, tasks)
	reloadedID, ok, err := cold.BatchByWorkflowRun(ctx, wfRunID)
	testutil.FailErr(t, "cold BatchByWorkflowRun", err)
	if !ok {
		t.Fatal("missing reloaded batch")
	}
	reloadedUnits, err := cold.ListUnits(ctx, reloadedID)
	testutil.FailErr(t, "cold ListUnits", err)
	if len(reloadedUnits) != 1 || reloadedUnits[0].Status != api.LegStatusCanceled {
		t.Fatalf("reloadedUnits = %+v, want canceled", reloadedUnits)
	}
}

func TestRuntimeFailedAdmissionCleansUpHeldJob(t *testing.T) {
	const sessionID = "coord-failed-admit"
	records, _, tasks, iq, rt := newProductionTopologyFixture(t, "failed-admit", sessionID, "")
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	// Close the worker externally so AdmitRound fails after Enqueue.
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	_, err = records.Close(ctx, actor, workerrecords.Op{ID: "close-before-admit"}, units[0].WorkerID, "external close")
	testutil.FailErr(t, "Close worker", err)

	_, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
	if dErr == nil {
		t.Fatal("expected AdmitRound error on closed worker")
	}
	if errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit err = %v, must not masquerade as ErrTopologyBatchAborted", dErr)
	}

	jobID := iq.lastEnqueuedJob()
	if jobID == "" {
		t.Fatal("expected held job to have been enqueued before AdmitRound")
	}
	task, ok := tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("orphaned held job %s = (%v, %+v), want canceled", jobID, ok, task)
	}
}

func TestRuntimeAbortCancelsAJobLeftHeldByAFailedAdmission(t *testing.T) {
	const sessionID = "coord-failed-admit-cancel"
	records, _, tasks, iq, rt := newProductionTopologyFixture(t, "failed-admit-cancel", sessionID, "")
	ctx := t.Context()
	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), Pattern: orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore"},
		{ID: "u2", WorkID: "subtask-1", AgentType: "path-explorer", Prompt: "Explore"},
	})
	testutil.FailErr(t, "CreateBatch", err)
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	_, err = records.Close(ctx, actor, workerrecords.Op{ID: "close-before-admit"}, units[0].WorkerID, "external close")
	testutil.FailErr(t, "Close worker", err)
	cancelFail := errors.New("queue cancel unavailable")
	iq.onBeforeCancel = func(context.Context, string) error { return cancelFail }

	if _, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID); !errors.Is(err, cancelFail) {
		t.Fatalf("DispatchUnit err = %v, want %v beside the refused admission", err, cancelFail)
	}
	jobID := iq.lastEnqueuedJob()
	if task, ok := tasks.Get(jobID); !ok || task.Status != api.WorkerStatusHeld {
		t.Fatalf("job %s = (%v, %+v), want held", jobID, ok, task)
	}

	iq.onBeforeCancel = nil
	testutil.FailErr(t, "AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
	if task, ok := tasks.Get(jobID); !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("job %s after the abort = (%v, %+v), want canceled", jobID, ok, task)
	}
}

func TestRuntimeFailedReleaseCleansUpHeldJobAndSettlesRound(t *testing.T) {
	const sessionID = "coord-failed-release"
	records, _, tasks, iq, rt := newProductionTopologyFixture(t, "failed-release", sessionID, "")
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	releaseErr := errors.New("release failed")
	iq.onBeforeRel = func(_ context.Context, _ string) error { return releaseErr }

	_, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
	if !errors.Is(dErr, releaseErr) {
		t.Fatalf("DispatchUnit err = %v, want %v", dErr, releaseErr)
	}
	if errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit err = %v, must not wrap ErrTopologyBatchAborted", dErr)
	}

	jobID := iq.lastEnqueuedJob()
	task, ok := tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("held job %s = (%v, %+v), want canceled", jobID, ok, task)
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[0].WorkerID)
	testutil.FailErr(t, "Rounds", err)
	if len(rounds) != 1 || rounds[0].SettledAt == "" {
		t.Fatalf("rounds = %+v, want 1 settled round", rounds)
	}
}

func TestRuntimeUnrelatedBatchesDoNotBlockAndStaleUpdatesDoNotResurrect(t *testing.T) {
	const sessionA = "coord-batch-a"
	const sessionB = "coord-batch-b"
	sqlDB := testdbfixture.Open(t, "unrelated-batches.db")
	testdbseed.InsertSession(t, sqlDB, sessionA, testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, sqlDB, sessionB, testdbseed.DefaultProjectID)

	records := workerrecords.New(sqlDB)
	services := worker.NewSQLServices(sqlDB, 8)
	sqlQueue, tasks := services.Queue, services.Tasks
	iq := &interceptQueue{WorkerQueue: sqlQueue}
	rt := workertopology.New(records, iq, tasks)
	ctx := t.Context()

	batchA, unitsA, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionA,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
	}, []orchestration.TopologyUnit{
		{ID: "a1", WorkID: "stage-a", AgentType: "path-explorer", Prompt: "A"},
	})
	testutil.FailErr(t, "CreateBatch A", err)

	batchB, unitsB, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionB,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
	}, []orchestration.TopologyUnit{
		{ID: "b1", WorkID: "stage-b", AgentType: "path-explorer", Prompt: "B"},
	})
	testutil.FailErr(t, "CreateBatch B", err)

	blockedA := make(chan struct{}, 1)
	releaseA := make(chan struct{})
	iq.onAfterEnqueue = func(_ context.Context, task api.WorkerTask, _ string) {
		if task.ParentSessionID == sessionA {
			blockedA <- struct{}{}
			<-releaseA
		}
	}

	doneA := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batchA.ID, unitsA[0].ID)
		doneA <- dErr
	}()
	<-blockedA

	// While Batch A is blocked in Enqueue, Batch B must dispatch and complete freely.
	settledB, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batchB.ID, unitsB[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "B done",
	})
	testutil.FailErr(t, "DispatchAndSettle B", err)
	if settledB.Status != api.LegStatusComplete {
		t.Fatalf("settledB = %+v, want complete", settledB)
	}
	gotB, err := rt.GetBatch(ctx, batchB.ID)
	testutil.FailErr(t, "GetBatch B", err)
	if gotB.Status != orchestration.TopologyBatchDone {
		t.Fatalf("batchB status = %q, want done", gotB.Status)
	}

	close(releaseA)
	testutil.FailErr(t, "DispatchUnit A", <-doneA)
	testutil.FailErr(t, "AbortBatch A", rt.AbortBatch(ctx, batchA.ID, "user canceled"))

	// DispatchUnit after AbortBatch must fail with ErrTopologyBatchAborted without enqueuing.
	beforeJobs := iq.enqueuedCount()
	_, afterErr := rt.DispatchUnit(ctx, batchA.ID, unitsA[0].ID)
	if !errors.Is(afterErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit after abort = %v, want ErrTopologyBatchAborted", afterErr)
	}
	if iq.enqueuedCount() != beforeJobs {
		t.Fatalf("DispatchUnit after abort enqueued %d extra jobs", iq.enqueuedCount()-beforeJobs)
	}

	// Stale UpdateUnit with non-terminal status must not resurrect canceled unit or aborted batch.
	stale := unitsA[0]
	stale.Status = api.LegStatusPending
	stale.JobID = ""
	testutil.FailErr(t, "stale UpdateUnit", rt.UpdateUnit(ctx, batchA.ID, stale))
	gotUnitA, err := rt.GetUnit(ctx, batchA.ID, unitsA[0].ID)
	testutil.FailErr(t, "GetUnit A", err)
	if gotUnitA.Status != api.LegStatusCanceled {
		t.Fatalf("unitA resurrected to %q, want canceled", gotUnitA.Status)
	}
	gotA, err := rt.GetBatch(ctx, batchA.ID)
	testutil.FailErr(t, "GetBatch A", err)
	if gotA.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batchA resurrected to %q, want aborted", gotA.Status)
	}
}

func TestRuntimeAbortQueueCancelFailureAfterAdmitRetriesJobAndSettlesRound(t *testing.T) {
	const sessionID = "coord-cancel-fail-post-admit"
	const wfRunID = "wf-cancel-fail-post-admit"
	records, _, tasks, iq, rt := newProductionTopologyFixture(t, "cancel-fail-post-admit", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	cancelFail := errors.New("queue cancel unavailable after admit")
	iq.onBeforeCancel = func(_ context.Context, _ string) error { return cancelFail }

	admitted := make(chan string, 1)
	releaseAdmit := make(chan struct{})
	workertopology.SetOnAfterAdmitForTest(rt, func(_, _, jobID string) {
		admitted <- jobID
		<-releaseAdmit
	})
	abortWaiting := make(chan struct{}, 1)
	workertopology.SetOnAbortWaitingForTest(rt, func(string) {
		abortWaiting <- struct{}{}
	})

	dispatchDone := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
		dispatchDone <- dErr
	}()

	jobID := <-admitted
	abortDone := make(chan error, 1)
	go func() {
		abortDone <- rt.AbortBatch(ctx, batch.ID, "human_abort")
	}()
	<-abortWaiting
	close(releaseAdmit)

	dErr := <-dispatchDone
	if !errors.Is(dErr, cancelFail) {
		t.Fatalf("DispatchUnit err = %v, want %v", dErr, cancelFail)
	}
	if errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit err = %v, must not wrap ErrTopologyBatchAborted on failed cancel", dErr)
	}
	aErr := <-abortDone
	if !errors.Is(aErr, cancelFail) {
		t.Fatalf("AbortBatch err = %v, want %v", aErr, cancelFail)
	}

	// Pre-recovery: unit must NOT be falsely marked canceled, job still held, round unsettled.
	gotUnit, err := rt.GetUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "GetUnit pre-recovery", err)
	if gotUnit.Status.IsTerminal() {
		t.Fatalf("pre-recovery unit status = %q, must remain non-terminal until cancel succeeds", gotUnit.Status)
	}
	task, ok := tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusHeld {
		t.Fatalf("pre-recovery job %s = (%v, %+v), want held", jobID, ok, task)
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[0].WorkerID)
	testutil.FailErr(t, "Rounds pre-recovery", err)
	if len(rounds) != 1 || rounds[0].SettledAt != "" {
		t.Fatalf("pre-recovery rounds = %+v, want 1 unsettled round", rounds)
	}

	// Clear fault and retry AbortBatch: job canceled and round durably settled.
	iq.mu.Lock()
	iq.onBeforeCancel = nil
	iq.mu.Unlock()
	testutil.FailErr(t, "retry AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))

	task, ok = tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("recovered job %s = (%v, %+v), want canceled", jobID, ok, task)
	}
	rounds, err = records.Rounds(ctx, actor, units[0].WorkerID)
	testutil.FailErr(t, "Rounds post-recovery", err)
	if len(rounds) != 1 || rounds[0].SettledAt == "" {
		t.Fatalf("post-recovery rounds = %+v, want 1 settled round", rounds)
	}
	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch post-recovery", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("post-recovery batch status = %q, want aborted", gotBatch.Status)
	}
}

func TestRuntimeAbortCanceledWaitReturnsWithoutUnsafeDispatchAndRetriesCleanly(t *testing.T) {
	const sessionID = "coord-abort-ctx-cancel"
	const wfRunID = "wf-abort-ctx-cancel"
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixture(t, "abort-ctx-cancel", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u1", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Explore 1", Phase: "triage"},
		{ID: "u2", WorkID: "subtask-1", AgentType: "path-explorer", Prompt: "Explore 2", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	enqueued := make(chan string, 1)
	releaseEnqueue := make(chan struct{})
	iq.onAfterEnqueue = func(_ context.Context, _ api.WorkerTask, jobID string) {
		enqueued <- jobID
		<-releaseEnqueue
	}
	abortWaiting := make(chan struct{}, 1)
	workertopology.SetOnAbortWaitingForTest(rt, func(string) {
		abortWaiting <- struct{}{}
	})

	dispatchDone := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
		dispatchDone <- dErr
	}()
	jobID := <-enqueued

	abortCtx, cancelAbort := context.WithCancel(ctx)
	abortDone := make(chan error, 1)
	go func() {
		abortDone <- rt.AbortBatch(abortCtx, batch.ID, "human_abort")
	}()
	<-abortWaiting
	cancelAbort()

	if err := <-abortDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled AbortBatch err = %v, want context.Canceled", err)
	}

	// While abort is incomplete, a new DispatchUnit must NOT enqueue unsafely and must NOT claim confirmed abort.
	beforeJobs := iq.enqueuedCount()
	_, secondErr := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	if secondErr == nil {
		t.Fatal("expected error dispatching unit while abort is incomplete")
	}
	if errors.Is(secondErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("second DispatchUnit err = %v, must not return ErrTopologyBatchAborted before abort confirms", secondErr)
	}
	if iq.enqueuedCount() != beforeJobs {
		t.Fatalf("second DispatchUnit unsafely enqueued %d jobs", iq.enqueuedCount()-beforeJobs)
	}

	// Release first dispatch; it cleans up its held job and reports incomplete abort (not confirmed).
	close(releaseEnqueue)
	firstErr := <-dispatchDone
	if firstErr == nil {
		t.Fatal("expected error from in-flight dispatch after canceled abort")
	}
	if errors.Is(firstErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("first DispatchUnit err = %v, must not return ErrTopologyBatchAborted before abort confirms", firstErr)
	}

	// Retry AbortBatch with a live context: commits TopologyBatchAborted cleanly.
	testutil.FailErr(t, "retry AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
	task, ok := tasks.Get(jobID)
	if !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("job %s = (%v, %+v), want canceled", jobID, ok, task)
	}
	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted {
		t.Fatalf("batch status = %q, want aborted", gotBatch.Status)
	}
	cold := workertopology.New(records, sqlQueue, tasks)
	reloadedID, ok, err := cold.BatchByWorkflowRun(ctx, wfRunID)
	testutil.FailErr(t, "cold BatchByWorkflowRun", err)
	if !ok {
		t.Fatal("missing reloaded batch")
	}
	reloadedUnits, err := cold.ListUnits(ctx, reloadedID)
	testutil.FailErr(t, "cold ListUnits", err)
	for _, u := range reloadedUnits {
		if u.Status != api.LegStatusCanceled {
			t.Fatalf("reloaded unit %s status = %q, want canceled", u.ID, u.Status)
		}
	}
}

func TestRuntimeAbortAfterAdmitLastUnitConfirmsAborted(t *testing.T) {
	for _, tc := range []struct {
		name            string
		withDoneSibling bool
	}{
		{name: "single_unit", withDoneSibling: false},
		{name: "with_completed_sibling", withDoneSibling: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sessionID := "coord-abort-last-" + tc.name
			wfRunID := "wf-abort-last-" + tc.name
			records, sqlQueue, tasks, _, rt := newProductionTopologyFixture(t, "abort-last-"+tc.name, sessionID, wfRunID)
			ctx := t.Context()

			planned := []orchestration.TopologyUnit{
				{ID: "u-target", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Target", Phase: "triage"},
			}
			if tc.withDoneSibling {
				planned = []orchestration.TopologyUnit{
					{ID: "u-done", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Done sibling", Phase: "triage"},
					{ID: "u-target", WorkID: "subtask-1", AgentType: "path-explorer", Prompt: "Target", Phase: "triage"},
				}
			}
			batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
				SessionID:     sessionID,
				ProjectID:     testdbseed.DefaultProjectID,
				WorkspacePath: t.TempDir(),
				WorkflowRunID: wfRunID,
				Pattern:       orchestration.TopologyFanOut,
			}, planned)
			testutil.FailErr(t, "CreateBatch", err)

			targetUnit := units[0]
			if tc.withDoneSibling {
				settled, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
					Status:  "complete",
					Summary: "sibling complete",
				})
				testutil.FailErr(t, "DispatchAndSettle sibling", err)
				if settled.Status != api.LegStatusComplete {
					t.Fatalf("sibling status = %q, want complete", settled.Status)
				}
				targetUnit = units[1]
			}

			admitted := make(chan string, 1)
			releaseAdmit := make(chan struct{})
			workertopology.SetOnAfterAdmitForTest(rt, func(_, unitID, jobID string) {
				if unitID == targetUnit.ID {
					admitted <- jobID
					<-releaseAdmit
				}
			})
			abortWaiting := make(chan struct{}, 1)
			workertopology.SetOnAbortWaitingForTest(rt, func(string) {
				abortWaiting <- struct{}{}
			})

			dispatchDone := make(chan error, 1)
			go func() {
				_, dErr := rt.DispatchUnit(ctx, batch.ID, targetUnit.ID)
				dispatchDone <- dErr
			}()

			jobID := <-admitted
			abortDone := make(chan error, 1)
			go func() {
				abortDone <- rt.AbortBatch(ctx, batch.ID, "human_abort")
			}()
			<-abortWaiting
			close(releaseAdmit)

			dErr := <-dispatchDone
			if !errors.Is(dErr, orchestration.ErrTopologyBatchAborted) {
				t.Fatalf("DispatchUnit err = %v, want ErrTopologyBatchAborted", dErr)
			}
			testutil.FailErr(t, "AbortBatch", <-abortDone)

			// Job canceled, round settled, batch confirmed TopologyBatchAborted.
			task, ok := tasks.Get(jobID)
			if !ok || task.Status != api.WorkerStatusCanceled {
				t.Fatalf("job %s = (%v, %+v), want canceled", jobID, ok, task)
			}
			actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
			rounds, err := records.Rounds(ctx, actor, targetUnit.WorkerID)
			testutil.FailErr(t, "Rounds", err)
			if len(rounds) != 1 || rounds[0].SettledAt == "" {
				t.Fatalf("rounds = %+v, want 1 settled round", rounds)
			}
			gotBatch, err := rt.GetBatch(ctx, batch.ID)
			testutil.FailErr(t, "GetBatch", err)
			if gotBatch.Status != orchestration.TopologyBatchAborted || gotBatch.Reason != "human_abort" {
				t.Fatalf("batch = (%q, %q), want (aborted, human_abort)", gotBatch.Status, gotBatch.Reason)
			}
			gotTarget, err := rt.GetUnit(ctx, batch.ID, targetUnit.ID)
			testutil.FailErr(t, "GetUnit target", err)
			if gotTarget.Status != api.LegStatusCanceled {
				t.Fatalf("target unit status = %q, want canceled", gotTarget.Status)
			}
		})
	}
}

func TestRuntimeAbortPublishesAbortedWhenGetBatchRacesAfterQueueCancel(t *testing.T) {
	const sessionID = "coord-abort-pub-race"
	const wfRunID = "wf-abort-pub-race"
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixture(t, "abort-pub-race", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{
		{ID: "u-done", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Done probe", Phase: "triage"},
		{ID: "u-active", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Active probe", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	settled, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "usable sibling",
	})
	testutil.FailErr(t, "DispatchAndSettle sibling", err)
	if settled.Status != api.LegStatusComplete {
		t.Fatalf("sibling status = %q, want complete", settled.Status)
	}
	dispatched, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "DispatchUnit active", err)

	// Deterministically race a concurrent GetBatch between AbortBatch's
	// Queue.CancelTransition and final state update. GetBatch must wait for
	// AbortBatch to settle and observe TopologyBatchAborted, never Failed.
	racedGetBatch := false
	type batchReadResult struct {
		batch *orchestration.TopologyBatch
		err   error
	}
	raceResCh := make(chan batchReadResult, 1)
	iq.mu.Lock()
	iq.onAfterCancel = func(c context.Context, jobID string) {
		if jobID == dispatched.JobID && !racedGetBatch {
			racedGetBatch = true
			started := make(chan struct{})
			go func() {
				close(started)
				b, gErr := rt.GetBatch(c, batch.ID)
				raceResCh <- batchReadResult{batch: b, err: gErr}
			}()
			<-started
		}
	}
	iq.mu.Unlock()

	testutil.FailErr(t, "AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
	if !racedGetBatch {
		t.Fatal("expected onAfterCancel to run GetBatch before AbortBatch state update")
	}
	raceRes := <-raceResCh
	testutil.FailErr(t, "concurrent GetBatch during abort", raceRes.err)
	if raceRes.batch.Status != orchestration.TopologyBatchAborted || raceRes.batch.Reason != "human_abort" {
		t.Fatalf("concurrent GetBatch = (%q, %q), want (aborted, human_abort)", raceRes.batch.Status, raceRes.batch.Reason)
	}

	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch after abort", err)
	if gotBatch.Status != orchestration.TopologyBatchAborted || gotBatch.Reason != "human_abort" {
		t.Fatalf("batch = (%q, %q), want (aborted, human_abort)", gotBatch.Status, gotBatch.Reason)
	}
	_, afterErr := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	if !errors.Is(afterErr, orchestration.ErrTopologyBatchAborted) {
		t.Fatalf("DispatchUnit after abort = %v, want ErrTopologyBatchAborted", afterErr)
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[1].WorkerID)
	testutil.FailErr(t, "Rounds", err)
	if len(rounds) != 1 || rounds[0].SettledAt == "" {
		t.Fatalf("rounds = %+v, want 1 settled round", rounds)
	}
}

func TestRuntimeAbortPreservesIndependentCompletionBetweenListAndCancel(t *testing.T) {
	const sessionID = "coord-indep-complete"
	const wfRunID = "wf-indep-complete"
	records, sqlQueue, _, iq, rt := newProductionTopologyFixture(t, "indep-complete", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyFanOut,
	}, []orchestration.TopologyUnit{
		{ID: "u-last", WorkID: "subtask-0", AgentType: "path-explorer", Prompt: "Last unit", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	dispatched, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "DispatchUnit", err)

	// Deterministically complete the job in SQLQueue right before AbortBatch's
	// CancelTransition runs (with NO concurrent GetBatch/ListUnits observer).
	completedInHook := false
	iq.mu.Lock()
	iq.onBeforeCancel = func(c context.Context, jobID string) error {
		if jobID == dispatched.JobID && !completedInHook {
			completedInHook = true
			claimed, cErr := sqlQueue.ClaimNext(c, worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
			if cErr != nil || claimed == nil {
				t.Fatalf("ClaimNext = (%+v, %v)", claimed, cErr)
			}
			won, compErr := sqlQueue.Complete(c, claimed, api.WorkerResult{Status: "complete", Summary: "finished independently"})
			if compErr != nil || !won {
				t.Fatalf("Complete = (%v, %v)", won, compErr)
			}
		}
		return nil
	}
	iq.mu.Unlock()

	testutil.FailErr(t, "AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
	if !completedInHook {
		t.Fatal("expected onBeforeCancel hook to complete the job independently")
	}

	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchDone {
		t.Fatalf("batch status = %q, want done (must not overwrite independent completion with aborted)", gotBatch.Status)
	}
	gotUnit, err := rt.GetUnit(ctx, batch.ID, units[0].ID)
	testutil.FailErr(t, "GetUnit", err)
	if gotUnit.Status != api.LegStatusComplete {
		t.Fatalf("unit status = %q, want complete", gotUnit.Status)
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[0].WorkerID)
	testutil.FailErr(t, "Rounds", err)
	if len(rounds) != 1 || rounds[0].SettledAt == "" {
		t.Fatalf("rounds = %+v, want 1 settled round", rounds)
	}
}

func TestRuntimeAbortPreservesIndependentIndividualCancellation(t *testing.T) {
	const sessionID = "coord-indep-cancel"
	const wfRunID = "wf-indep-cancel"
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixture(t, "indep-cancel", sessionID, wfRunID)
	ctx := t.Context()

	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{
		{ID: "u-done", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Done probe", Phase: "triage"},
		{ID: "u-indep", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Independently canceled probe", Phase: "triage"},
	})
	testutil.FailErr(t, "CreateBatch", err)

	settled, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "usable probe",
	})
	testutil.FailErr(t, "DispatchAndSettle sibling", err)
	if settled.Status != api.LegStatusComplete {
		t.Fatalf("sibling status = %q, want complete", settled.Status)
	}
	dispatched, err := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
	testutil.FailErr(t, "DispatchUnit probe-1", err)

	// Cancel probe-1 independently in SQLQueue right before AbortBatch's
	// CancelTransition runs, using identical summary text to a batch abort,
	// so AbortBatch loses the cancel transition and human summary text cannot
	// claim batch-abort ownership.
	canceledIndependently := false
	iq.mu.Lock()
	iq.onBeforeCancel = func(_ context.Context, jobID string) error {
		if jobID == dispatched.JobID && !canceledIndependently {
			canceledIndependently = true
			won, cErr := sqlQueue.CancelTransition(ctx, jobID, &api.WorkerResult{
				Status:  "canceled",
				Summary: "topology:" + batch.ID + ":abort:human_abort",
			})
			if cErr != nil || !won {
				t.Fatalf("independent CancelTransition = (%v, %v)", won, cErr)
			}
		}
		return nil
	}
	iq.mu.Unlock()

	testutil.FailErr(t, "AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
	if !canceledIndependently {
		t.Fatal("expected onBeforeCancel hook to cancel probe-1 independently")
	}

	gotBatch, err := rt.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchFailed {
		t.Fatalf("batch status = %q, want failed (independent individual cancellation must not become TopologyBatchAborted)", gotBatch.Status)
	}
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	rounds, err := records.Rounds(ctx, actor, units[1].WorkerID)
	testutil.FailErr(t, "Rounds", err)
	if len(rounds) != 1 || rounds[0].SettledAt == "" {
		t.Fatalf("rounds = %+v, want 1 settled round", rounds)
	}
}

func TestRuntimeHeldJobAbortLostAckRecoversAcrossRestart(t *testing.T) {
	const sessionID = "coord-held-lost-ack"
	const wfRunID = "wf-held-lost-ack"
	sqlDB := testdbfixture.Open(t, "held-lost-ack.db")
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixtureOn(t, sqlDB, sessionID, wfRunID)
	ctx := t.Context()

	unitSpecs := []orchestration.TopologyUnit{
		{ID: "u-done", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Done probe", Phase: "triage"},
		{ID: "u-held", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Held probe", Phase: "triage"},
	}
	batchSpec := orchestration.TopologyBatch{
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}
	batch, units, err := rt.CreateBatch(ctx, batchSpec, unitSpecs)
	testutil.FailErr(t, "CreateBatch", err)

	settled, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "usable probe",
	})
	testutil.FailErr(t, "DispatchAndSettle probe-0", err)
	if settled.Status != api.LegStatusComplete {
		t.Fatalf("probe-0 status = %q, want complete", settled.Status)
	}

	enqueued := make(chan string, 1)
	releaseEnqueue := make(chan struct{})
	abortWaiting := make(chan struct{}, 1)
	workertopology.SetOnAbortWaitingForTest(rt, func(string) {
		select {
		case abortWaiting <- struct{}{}:
		default:
		}
	})

	var heldJobID string
	iq.mu.Lock()
	iq.onAfterEnqueue = func(_ context.Context, _ api.WorkerTask, jobID string) {
		enqueued <- jobID
		<-releaseEnqueue
	}
	iq.onAfterCancelErr = func(_ context.Context, jobID string, won bool) error {
		if jobID == heldJobID && won {
			return errors.New("injected lost cancel ack after SQLite commit")
		}
		return nil
	}
	iq.mu.Unlock()

	dispatchErrCh := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
		dispatchErrCh <- dErr
	}()

	heldJobID = <-enqueued

	abortCtx, cancelAbort := context.WithCancel(ctx)
	abortErrCh := make(chan error, 1)
	go func() {
		abortErrCh <- rt.AbortBatch(abortCtx, batch.ID, "human_abort")
	}()

	<-abortWaiting
	cancelAbort()
	if aErr := <-abortErrCh; !errors.Is(aErr, context.Canceled) {
		t.Fatalf("first AbortBatch err = %v, want context.Canceled", aErr)
	}

	close(releaseEnqueue)
	if dErr := <-dispatchErrCh; dErr == nil {
		t.Fatal("DispatchUnit returned nil, want lost-ack error")
	}

	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	if _, hasIntent, iErr := records.BatchAbortIntent(ctx, actor, batch.ID); iErr != nil || !hasIntent {
		t.Fatalf("BatchAbortIntent = (%v, %v), want durable intent persisted before the cancel", hasIntent, iErr)
	}
	if task, ok := tasks.Get(heldJobID); !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("held job %s status = (%v, %+v), want canceled", heldJobID, ok, task)
	}
	kind, _, hasHeldOp, opErr := records.Operation(ctx, actor, "topology:"+batch.ID+":abort:job:"+heldJobID)
	testutil.FailErr(t, "Operation held abort", opErr)
	if !hasHeldOp || kind != "topology_batch_abort_job" {
		t.Fatalf("held cancel op = (%v, %q), want (true, topology_batch_abort_job)", hasHeldOp, kind)
	}

	// Cleanup long after the crash must leave the unfinished abort to be found.
	expireReceipts := func() {
		t.Helper()
		cfg := db.DefaultRetention()
		cfg.OperationJournals = time.Nanosecond
		_, err := db.RunMaintenancePass(ctx, sqlDB, cfg, true)
		testutil.FailErr(t, "expire worker receipts", err)
	}
	expireReceipts()

	// A restarted host knows the batch only through its workers.
	restore := func(name string) (*workertopology.Runtime, string) {
		t.Helper()
		rt := workertopology.New(records, sqlQueue, tasks)
		restoredID, found, err := rt.BatchByWorkflowRun(ctx, wfRunID)
		testutil.FailErr(t, name+" BatchByWorkflowRun", err)
		if !found {
			t.Fatalf("%s: workflow batch not found", name)
		}
		return rt, restoredID
	}
	restarted, restoredID := restore("restarted")
	if _, err := restarted.DispatchUnit(ctx, restoredID, units[1].ID); err == nil {
		t.Fatal("restarted host dispatched a unit of a batch with a recorded abort")
	}
	testutil.FailErr(t, "restarted AbortBatch", restarted.AbortBatch(ctx, restoredID, "retried"))

	again, restoredID := restore("second restart")
	for name, rt := range map[string]*workertopology.Runtime{"retrying host": restarted, "next host": again} {
		gotBatch, err := rt.GetBatch(ctx, restoredID)
		testutil.FailErr(t, name+" GetBatch", err)
		if gotBatch.Status != orchestration.TopologyBatchAborted || gotBatch.Reason != "human_abort" {
			t.Fatalf("%s batch = %q (%q), want aborted (human_abort)", name, gotBatch.Status, gotBatch.Reason)
		}
	}
	expireReceipts()
	expireReceipts()
	for _, u := range units {
		if _, found, err := records.AbortedBatchOfWorker(ctx, actor, u.WorkerID); err != nil || found {
			t.Fatalf("finished abort of worker %s after cleanup = (%v, %v), want gone", u.WorkerID, found, err)
		}
	}
}

func TestRuntimeAbortCancelsNothingUntilItsIntentIsRecorded(t *testing.T) {
	const sessionID = "coord-unrecorded-abort"
	sqlDB := testdbfixture.Open(t, "unrecorded-abort.db")
	records, _, tasks, iq, rt := newProductionTopologyFixtureOn(t, sqlDB, sessionID, "")
	ctx := t.Context()
	batch, units, err := rt.CreateBatch(ctx, orchestration.TopologyBatch{
		SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), Pattern: orchestration.TopologyPack,
	}, []orchestration.TopologyUnit{{ID: "u", WorkID: "probe", AgentType: "path-explorer", Prompt: "Probe"}})
	testutil.FailErr(t, "CreateBatch", err)

	enqueued, release := make(chan string, 1), make(chan struct{})
	iq.mu.Lock()
	iq.onAfterEnqueue = func(_ context.Context, _ api.WorkerTask, jobID string) {
		enqueued <- jobID
		<-release
	}
	iq.mu.Unlock()
	dispatched := make(chan error, 1)
	go func() {
		_, err := rt.DispatchUnit(ctx, batch.ID, units[0].ID)
		dispatched <- err
	}()
	heldJobID := <-enqueued

	_, err = sqlDB.ExecContext(ctx, `CREATE TRIGGER refuse_abort_intent BEFORE INSERT ON worker_operations
		WHEN NEW.kind = '`+db.WorkerOperationBatchAbortIntent+`' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse abort intents", err)
	abortErr := rt.AbortBatch(ctx, batch.ID, "human_abort")
	close(release)
	testutil.FailErr(t, "dispatch beside an unrecorded abort", <-dispatched)
	if abortErr == nil {
		t.Fatal("AbortBatch succeeded without recording its intent")
	}
	if task, ok := tasks.Get(heldJobID); !ok || task.Status == api.WorkerStatusCanceled {
		t.Fatalf("job after an unrecorded abort = %+v, want still queued", task)
	}

	_, err = sqlDB.ExecContext(ctx, `DROP TRIGGER refuse_abort_intent`)
	testutil.FailErr(t, "accept abort intents", err)
	testutil.FailErr(t, "retry AbortBatch", rt.AbortBatch(ctx, batch.ID, "human_abort"))
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	if got, found, err := records.AbortedBatchOfWorker(ctx, actor, units[0].WorkerID); err != nil || !found || got != batch.ID {
		t.Fatalf("recorded abort of the worker = (%q, %v, %v), want %q", got, found, err, batch.ID)
	}
}

func TestRuntimeHeldJobIndependentCancelDoesNotClaimAbortWin(t *testing.T) {
	const sessionID = "coord-held-indep"
	const wfRunID = "wf-held-indep"
	records, sqlQueue, tasks, iq, rt := newProductionTopologyFixture(t, "held-indep", sessionID, wfRunID)
	ctx := t.Context()

	unitSpecs := []orchestration.TopologyUnit{
		{ID: "u-done", WorkID: "probe-0", AgentType: "path-explorer", Prompt: "Done probe", Phase: "triage"},
		{ID: "u-held", WorkID: "probe-1", AgentType: "path-explorer", Prompt: "Held probe", Phase: "triage"},
	}
	batchSpec := orchestration.TopologyBatch{
		ID:            "batch-held-indep",
		SessionID:     sessionID,
		ProjectID:     testdbseed.DefaultProjectID,
		WorkspacePath: t.TempDir(),
		WorkflowRunID: wfRunID,
		Pattern:       orchestration.TopologyPack,
	}
	batch, units, err := rt.CreateBatch(ctx, batchSpec, unitSpecs)
	testutil.FailErr(t, "CreateBatch", err)

	settled, err := workertopologytest.DispatchAndSettle(ctx, rt, sqlQueue, tasks, batch.ID, units[0].ID, api.WorkerResult{
		Status:  "complete",
		Summary: "usable probe",
	})
	testutil.FailErr(t, "DispatchAndSettle probe-0", err)
	if settled.Status != api.LegStatusComplete {
		t.Fatalf("probe-0 status = %q, want complete", settled.Status)
	}

	enqueued := make(chan string, 1)
	releaseEnqueue := make(chan struct{})
	abortWaiting := make(chan struct{}, 1)
	workertopology.SetOnAbortWaitingForTest(rt, func(string) {
		select {
		case abortWaiting <- struct{}{}:
		default:
		}
	})

	var heldJobID string
	canceledIndependently := false
	iq.mu.Lock()
	iq.onAfterEnqueue = func(_ context.Context, _ api.WorkerTask, jobID string) {
		enqueued <- jobID
		<-releaseEnqueue
	}
	iq.onBeforeCancel = func(_ context.Context, jobID string) error {
		if jobID == heldJobID && !canceledIndependently {
			canceledIndependently = true
			won, cErr := sqlQueue.CancelTransition(ctx, jobID, &api.WorkerResult{
				Status:  "canceled",
				Summary: "topology:" + batch.ID + ":abort:human_abort",
			})
			if cErr != nil || !won {
				t.Fatalf("independent held CancelTransition = (%v, %v)", won, cErr)
			}
		}
		return nil
	}
	iq.mu.Unlock()

	dispatchErrCh := make(chan error, 1)
	go func() {
		_, dErr := rt.DispatchUnit(ctx, batch.ID, units[1].ID)
		dispatchErrCh <- dErr
	}()

	heldJobID = <-enqueued

	abortCtx, cancelAbort := context.WithCancel(ctx)
	abortErrCh := make(chan error, 1)
	go func() {
		abortErrCh <- rt.AbortBatch(abortCtx, batch.ID, "human_abort")
	}()

	<-abortWaiting
	cancelAbort()
	if aErr := <-abortErrCh; !errors.Is(aErr, context.Canceled) {
		t.Fatalf("first AbortBatch err = %v, want context.Canceled", aErr)
	}

	close(releaseEnqueue)
	<-dispatchErrCh
	if !canceledIndependently {
		t.Fatal("expected onBeforeCancel hook to cancel held job independently")
	}

	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	_, _, hasHeldOp, opErr := records.Operation(ctx, actor, "topology:"+batch.ID+":abort:job:"+heldJobID)
	testutil.FailErr(t, "Operation held abort", opErr)
	if hasHeldOp {
		t.Fatal("independent held-job cancellation must not record batch-abort ownership operation")
	}

	_, err = records.Close(ctx, actor, workerrecords.Op{ID: "independent:close:" + units[1].ID}, units[1].WorkerID, "external_close")
	testutil.FailErr(t, "independent Close", err)

	restarted := workertopology.New(records, sqlQueue, tasks)
	_, _, err = restarted.CreateBatch(ctx, batchSpec, unitSpecs)
	testutil.FailErr(t, "restarted CreateBatch", err)

	gotBatch, err := restarted.GetBatch(ctx, batch.ID)
	testutil.FailErr(t, "restarted GetBatch", err)
	if gotBatch.Status != orchestration.TopologyBatchFailed {
		t.Fatalf("restarted batch status = %q, want failed (independent cancel must not become TopologyBatchAborted)", gotBatch.Status)
	}
}
