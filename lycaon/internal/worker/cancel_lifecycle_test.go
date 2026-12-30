package worker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerCancellationCoversEveryActiveState(t *testing.T) {

	for _, route := range []string{"job", "session", "workflow"} {
		for _, status := range []api.WorkerStatus{api.WorkerStatusPending, api.WorkerStatusHeld, api.WorkerStatusRunning, api.WorkerStatusWaiting} {
			t.Run(route+"/"+string(status), func(t *testing.T) {
				var queue WorkerQueue
				interrupted := 0
				onCancel := func(context.Context, string) error { interrupted++; return nil }

				database := testdbfixture.Open(t, "store.db")
				if route == "workflow" {
					testdbseed.InsertWorkflowRun(t, database, "run-1", "parent-1", testdbseed.DefaultProjectID)
				} else {
					testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
				}
				testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
				q := NewSQLServices(database, 1).Queue
				q.SetRunningCancel(onCancel)
				q.SetWorkflowDomains(&WorkflowDomains{Runs: &workflowAdmissionProbe{}, Tasks: &workflowAdmissionProbe{}})
				queue = q

				runID := ""
				if route == "workflow" {
					runID = "run-1"
				}
				admitted := api.WorkerStatusPending
				if status == api.WorkerStatusHeld {
					admitted = status
				}
				jobID, err := queue.Enqueue(t.Context(), api.WorkerTask{
					Status: admitted, HoldReason: pauseHold(admitted), ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
					WorkflowRunID: runID, AgentType: "implementer", Prompt: "bounded fixture", Brief: "fixture",
					ExecutionTarget: api.ExecutionTargetLocal,
				})
				testutil.FailErr(t, "enqueue cancellation fixture", err)
				testutil.FailErr(t, "bind cancellation child", queue.SetChildSessionID(t.Context(), jobID, "child-1"))
				switch status {
				case api.WorkerStatusRunning, api.WorkerStatusWaiting:
					claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "fixture", ExecutionTarget: api.ExecutionTargetLocal})
					testutil.FailErr(t, "claim cancellation fixture", err)
					if status == api.WorkerStatusWaiting {
						won, err := queue.Park(t.Context(), claimed)
						testutil.FailErr(t, "park cancellation fixture", err)
						if !won {
							t.Fatal("fixture did not park")
						}
					}
				case api.WorkerStatusPending, api.WorkerStatusHeld, api.WorkerStatusComplete, api.WorkerStatusFailed, api.WorkerStatusCanceled:
				}
				cancel := &CancelService{Queue: queue, Tasks: q.reads}
				switch route {
				case "job":
					_, err = cancel.CancelJob(t.Context(), jobID, "fixture canceled")
				case "session":
					err = cancel.AbortAllWorkers(t.Context(), "parent-1", testdbseed.DefaultProjectID, "fixture stopped")
				case "workflow":
					err = (&RunStopService{Queue: queue, Tasks: q.reads}).CancelWorkersByRunID(t.Context(), runID, "fixture stopped")
				}
				testutil.FailErr(t, "cancel active worker", err)
				got, ok := q.reads.Get(jobID)
				if !ok || got.Status != api.WorkerStatusCanceled {
					t.Fatalf("worker after %s cancel = %+v, want canceled", route, got)
				}
				// Retried and held jobs can retain a child runtime too.
				if interrupted != 1 {
					t.Fatalf("interrupts after %s cancel = %d want 1", route, interrupted)
				}
				testutil.FailErr(t, "repeat cancellation", queue.Cancel(t.Context(), jobID, nil))
				if interrupted != 1 {
					t.Fatalf("interrupts after repeat cancel = %d want 1", interrupted)
				}
			})
		}
	}

}

type parkedRuntimeExecutor struct {
	stopped string
	stopErr error
}

func (*parkedRuntimeExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	return api.WorkerResult{}, nil
}
func (e *parkedRuntimeExecutor) AbortWorkerRuntime(_ context.Context, task api.WorkerTask) error {
	e.stopped = task.ChildSessionID
	return e.stopErr
}

func TestPollerAbortReleasesParkedChildWithoutAnExecution(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "child-1", "parent-1")
	job, err := queue.Enqueue(t.Context(), api.WorkerTask{ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "fixture", Brief: "fixture"})
	testutil.FailErr(t, "enqueue parked cleanup", err)
	testutil.FailErr(t, "bind parked cleanup child", queue.SetChildSessionID(t.Context(), job, "child-1"))
	executor := &parkedRuntimeExecutor{}
	poller := NewLocalWorkerPoller(queue, queue.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	testutil.FailErr(t, "abort without live goroutine", poller.Abort(t.Context(), job))
	if executor.stopped != "child-1" {
		t.Fatalf("stopped child=%q", executor.stopped)
	}
}

func TestPollerAbortReportsParkedRuntimeFailure(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "child-1", "parent-1")
	job, err := queue.Enqueue(t.Context(), api.WorkerTask{ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "fixture", Brief: "fixture"})
	testutil.FailErr(t, "enqueue cleanup failure", err)
	testutil.FailErr(t, "bind cleanup failure child", queue.SetChildSessionID(t.Context(), job, "child-1"))
	cleanupErr := errors.New("cleanup failed")
	executor := &parkedRuntimeExecutor{stopErr: cleanupErr}
	poller := NewLocalWorkerPoller(queue, queue.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	if err := poller.Abort(t.Context(), job); !errors.Is(err, cleanupErr) {
		t.Fatalf("abort error = %v, want %v", err, cleanupErr)
	}
	if executor.stopped != "child-1" {
		t.Fatalf("stopped child = %q", executor.stopped)
	}
}

func TestPollerAbortRequiresExecutorForRetainedTask(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent-1")
	job, err := queue.Enqueue(t.Context(), api.WorkerTask{ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, AgentType: "implementer", Prompt: "fixture", Brief: "fixture"})
	testutil.FailErr(t, "enqueue missing executor", err)
	poller := NewLocalWorkerPoller(queue, queue.reads, nil, DefaultWorkersConfig(), discardOutcomeRecorder{})
	if err := poller.Abort(t.Context(), job); err == nil {
		t.Fatal("cleanup succeeded without an executor")
	}
	testutil.FailErr(t, "abort absent task", poller.Abort(t.Context(), "absent"))
}

type blockingRuntimeExecutor struct{}

func (*blockingRuntimeExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	return api.WorkerResult{}, nil
}

func (*blockingRuntimeExecutor) AbortWorkerRuntime(ctx context.Context, _ api.WorkerTask) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(500 * time.Millisecond):
		return errors.New("runtime release ignored caller deadline")
	}
}

func TestPollerAbortRespectsCallerDeadlineDuringRuntimeRelease(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "child-1", "parent-1")
	job, err := queue.Enqueue(t.Context(), api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
	})
	testutil.FailErr(t, "enqueue deadline abort job", err)
	testutil.FailErr(t, "bind deadline abort child", queue.SetChildSessionID(t.Context(), job, "child-1"))

	poller := NewLocalWorkerPoller(queue, queue.reads, &blockingRuntimeExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	abortCtx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()

	err = poller.Abort(abortCtx, job)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Abort with stalled runtime err = %v, want context.DeadlineExceeded", err)
	}
}

var errJobUnreadable = errors.New("job unreadable")

// failingReads fails the next reads of a job.
type failingReads struct {
	WorkerTasks
	failures int
}

func (r *failingReads) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if r.failures > 0 {
		r.failures--
		return nil, false, errJobUnreadable
	}
	return r.WorkerTasks.ReadTask(ctx, jobID)
}

type recordedCancellations []string

func (r *recordedCancellations) Append(_ context.Context, _ string, in workeroutcomes.CancellationInput) error {
	*r = append(*r, in.JobID)
	return nil
}

func (*recordedCancellations) Terminal(context.Context, string, string) {}

// A job that cannot be read is not a missing job. Every way to end one says so,
// records nothing from the failed read, and works when it is tried again.
func TestJobIsNotEndedFromAFailedRead(t *testing.T) {
	const reason = "fixture stopped"
	for name, arrange := range map[string]func(queue *SQLQueue, reads *failingReads, jobID string) (end func(context.Context) error, recorded func() int){
		"a person cancels": func(queue *SQLQueue, reads *failingReads, jobID string) (func(context.Context) error, func() int) {
			records := &recordedCancellations{}
			service := &CancelService{Queue: queue, Tasks: reads, Cancellations: records, Events: records}
			return func(ctx context.Context) error {
				_, err := service.CancelJob(ctx, jobID, reason)
				return err
			}, func() int { return len(*records) }
		},
		"its workflow run stops": func(queue *SQLQueue, reads *failingReads, jobID string) (func(context.Context) error, func() int) {
			records := &recordedCancellations{}
			service := &RunStopService{Queue: queue, Tasks: reads, Cancellations: records}
			return func(ctx context.Context) error {
				return service.cancelTask(ctx, api.WorkerTask{ID: jobID, ParentSessionID: "parent", Status: api.WorkerStatusPending}, reason)
			}, func() int { return len(*records) }
		},
		"the report is compiled": func(queue *SQLQueue, reads *failingReads, jobID string) (func(context.Context) error, func() int) {
			reports := 0
			return func(ctx context.Context) error {
				result, err := cancellationResultForJob(ctx, reads, jobID, ChangeReportDeps{})
				if result != nil {
					reports++
				}
				return err
			}, func() int { return reports }
		},
		"its runtime is released": func(queue *SQLQueue, reads *failingReads, jobID string) (func(context.Context) error, func() int) {
			executor := &parkedRuntimeExecutor{}
			poller := NewLocalWorkerPoller(queue, reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
			return func(ctx context.Context) error { return poller.Abort(ctx, jobID) }, func() int {
				if executor.stopped == "" {
					return 0
				}
				return 1
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := cancellationQueue(t)
			jobID := enqueueCancellationWorker(t, base)
			testdbseed.InsertSession(t, base.store.db, "child", testdbseed.DefaultProjectID)
			testutil.FailErr(t, "bind child", base.SetChildSessionID(t.Context(), jobID, "child"))
			end, recorded := arrange(base, &failingReads{WorkerTasks: base.reads, failures: 1}, jobID)
			if err := end(t.Context()); !errors.Is(err, errJobUnreadable) || recorded() != 0 {
				t.Fatalf("with an unreadable job: err=%v records=%d, want the read failure and none", err, recorded())
			}
			if err := end(t.Context()); err != nil || recorded() != 1 {
				t.Fatalf("tried again: err=%v records=%d, want one", err, recorded())
			}
		})
	}
}

// A canceled execution keeps its runtime while its job cannot be read, and the
// recovery of its expired claim releases it.
func TestCancellationIsNotSettledFromAFailedRead(t *testing.T) {
	base := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
	jobID := enqueueCancellationWorker(t, base)
	task := claimCancellationWorker(t, base)
	testutil.FailErr(t, "bind child", base.SetChildSessionID(t.Context(), jobID, "child"))
	reads := &failingReads{WorkerTasks: base.reads, failures: 1}
	executor := &parkedRuntimeExecutor{}
	poller := NewLocalWorkerPoller(base, reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	base.SetRunningCancel(poller.Abort)

	poller.settleCancellation(t.Context(), task, nil)
	if got, ok := base.reads.Get(jobID); !ok || got.Status != api.WorkerStatusRunning || executor.stopped != "" {
		t.Fatalf("settled from an unreadable job: %+v, released child %q", got, executor.stopped)
	}
	reads.failures = 1
	if won, err := poller.claimCancellationSettlement(t.Context(), task); won || !errors.Is(err, errJobUnreadable) {
		t.Fatalf("settlement of an unreadable job: won=%v err=%v, want the read failure", won, err)
	}
	expireCancellationClaim(t, base, jobID)
	recovered, err := base.RecoverExpiredClaims(t.Context())
	testutil.FailErr(t, "recover the cancellation", err)
	if len(recovered) != 1 || recovered[0].Status != api.WorkerStatusCanceled || executor.stopped != "child" {
		t.Fatalf("recovered = %+v, released child %q", recovered, executor.stopped)
	}
}

func TestDamagedReviewLeavesOtherWorkersRunnable(t *testing.T) {
	for name, subject := range map[string]string{"wrong shape": `["result"]`, "no checkpoint": `{"result_id":"result"}`, "no result": `{"checkpoint_id":"cp"}`, "ordinary read": ""} {
		t.Run(name, func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			ctx, q := t.Context(), f.queue
			insert := func(id, child string) {
				t.Helper()
				testutil.FailErr(t, "insert "+id, q.store.InsertTask(ctx, api.WorkerTask{
					ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: child,
					AgentType: "repo-researcher", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
					Prompt: "read", Brief: "read", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead},
				}))
			}
			insert("first", "child")
			spec := workerrecords.RoundSpec{JobID: "first", ExecutionTarget: "local"}
			if subject != "" {
				spec.ReviewSubject = []byte(subject)
				if _, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "bad"}, f.workerID, spec); !errors.Is(err, workerrecords.ErrInvalidRound) {
					t.Fatalf("invalid review admitted: %v", err)
				}
				spec.ReviewSubject = []byte(`{"result_id":"result","checkpoint_id":"cp"}`)
			}
			_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit"}, f.workerID, spec)
			testutil.FailErr(t, "admit", err)
			if subject != "" {
				_, err = f.db.ExecContext(ctx, `UPDATE worker_rounds SET review_subject_json=? WHERE job_id='first'`, subject)
				testutil.FailErr(t, "damage review", err)
				_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET error='earlier error', failure_json='{"code":"failed","message":"earlier failure"}' WHERE id='first'`)
				testutil.FailErr(t, "record earlier failure", err)
			}
			insert("second", "")
			tasks, err := q.reads.List(ctx, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "list", err)
			if len(tasks) != 2 {
				t.Fatalf("listed %d jobs", len(tasks))
			}
			for _, task := range tasks {
				if (task.Failure != nil) != (task.ID == "first" && subject != "") {
					t.Fatalf("wrong failure for %s: %+v", task.ID, task.Failure)
				}
				if task.Failure != nil {
					_, _, cause := workerrecords.DecodeReviewSubject(task.ID, subject)
					if !errors.Is(cause, workerrecords.ErrReviewSubjectUnreadable) || task.Failure.Code != "failed" ||
						task.Error != "earlier failure\nearlier error\n"+cause.Error() || task.Failure.Message != task.Error {
						t.Fatalf("lost job failure: %+v error=%q cause=%v", task.Failure, task.Error, cause)
					}
				}
			}
			replay := accountReplayedReview(ctx, TaskToolDeps{WorkerRecords: f.records}, tools.ToolContext{}, "first")
			req := ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
			got, err := q.ClaimNext(ctx, req)
			testutil.FailErr(t, "claim healthy job", err)
			if subject == "" {
				if got.ID != "first" || replay != nil {
					t.Fatalf("ordinary read: %s, %v", got.ID, replay)
				}
				return
			}
			if got.ID != "second" || !errors.Is(replay, workerrecords.ErrReviewSubjectUnreadable) {
				t.Fatalf("claimed %s, replay %v", got.ID, replay)
			}
			cancel := func(ctx context.Context, id string) error {
				return q.Cancel(ctx, id, &api.WorkerResult{Status: "canceled"})
			}
			testutil.FailErr(t, "finish other job", cancel(ctx, got.ID))
			if next, err := q.ClaimNext(ctx, req); next != nil || !errors.Is(err, workerrecords.ErrReviewSubjectUnreadable) {
				t.Fatalf("damaged job claim: %+v %v", next, err)
			}
			if name == "wrong shape" {
				_, err = f.ops.Stop(ctx, f.coord, workerrecords.Op{ID: "stop"}, "surveyor", "stop", cancel)
			} else {
				err = cancel(ctx, "first")
			}
			testutil.FailErr(t, "cancel unreadable job", err)
			if err := workerrecords.CheckBranchRelease(ctx, db.New(f.db), "first"); !errors.Is(err, workerrecords.ErrReviewSubjectUnreadable) {
				t.Fatalf("release with damaged subject: %v", err)
			}
			pending, err := q.reads.ListPendingOutcomes(ctx)
			testutil.FailErr(t, "read both outcomes", err)
			if len(pending) != 2 || pending[0].Status != api.WorkerStatusCanceled || pending[1].Status != api.WorkerStatusCanceled {
				t.Fatalf("pending outcomes %+v", pending)
			}
		})
	}
}

func TestClaimRequiresReadablePrerequisiteAssignment(t *testing.T) {
	f := newWorkerToolsFixture(t)
	ctx, q := t.Context(), f.queue
	insert := func(id, child string) {
		t.Helper()
		testutil.FailErr(t, "insert "+id, q.store.InsertTask(ctx, api.WorkerTask{ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "coord", ChildSessionID: child, AgentType: "repo-researcher", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal, Prompt: "read", Brief: "read", Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}}))
	}
	insert("producer", "child")
	_, err := f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "review"}, f.workerID, workerrecords.RoundSpec{JobID: "producer", ExecutionTarget: "local", ReviewSubject: []byte(`{"result_id":"result","checkpoint_id":"cp"}`)})
	testutil.FailErr(t, "admit producer", err)
	_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET status='complete',result_json='{"status":"complete"}' WHERE id='producer'`)
	testutil.FailErr(t, "complete producer", err)
	insert("dependent", "")
	_, err = f.db.ExecContext(ctx, `INSERT INTO worker_prerequisites(worker_job_id,prerequisite_id) VALUES('dependent','producer')`)
	testutil.FailErr(t, "bind dependent", err)
	req := ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
	verify := func(ready bool) {
		t.Helper()
		producer, found, err := q.store.readTask(ctx, "producer")
		if err != nil || !found || api.WorkerOutputReady(producer) != ready {
			t.Fatalf("producer: %+v %v", producer, err)
		}
		dependent, found, err := q.store.readTask(ctx, "dependent")
		if err != nil || !found || dependent.Status != api.WorkerStatusPending || len(dependent.Dependencies) != 1 || dependent.Dependencies[0].State != api.WorkerOutputState(producer) || (dependent.Failure == nil) != ready {
			t.Fatalf("dependent: %+v %v", dependent, err)
		}
	}
	verify(true)
	_, err = f.db.ExecContext(ctx, `UPDATE worker_rounds SET review_subject_json='{}' WHERE job_id='producer'`)
	testutil.FailErr(t, "damage producer review", err)
	if job, err := q.ClaimNext(ctx, req); job != nil || !errors.Is(err, workerrecords.ErrReviewSubjectUnreadable) {
		t.Fatalf("damaged assignment admitted: %+v %v", job, err)
	}
	verify(false)
	insert("independent", "")
	job, err := q.ClaimNext(ctx, req)
	if err != nil || job == nil || job.ID != "independent" {
		t.Fatalf("healthy job skipped: %+v %v", job, err)
	}
	verify(false)
}
