package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSQLQueueParksAndResumesWorkerWait(t *testing.T) {
	for _, completionOnly := range []bool{false, true} {
		t.Run(fmt.Sprintf("completion_only=%v", completionOnly), func(t *testing.T) {
			deadline := time.Now().UTC().Add(time.Minute)
			if completionOnly {
				deadline = time.Time{}
			}
			database := testdbfixture.Open(t, "store.db")
			testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
			testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
			queue := NewSQLServices(database, 1).Queue
			jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: "wait for service", Brief: "Wait for service",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue waiting worker", err)
			testutil.FailErr(t, "bind waiting child session", queue.SetChildSessionID(t.Context(), jobID, "child-1"))
			claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim waiting worker", err)

			waits := &awaitstore.Store{DB: database}
			lease, err := waits.Arm(t.Context(), awaitstore.Lease{
				SessionID: "child-1", RootSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				WorkerJobID: jobID, ToolCallID: "wait-call", ProfileID: "implement",
				Deadline:   deadline,
				Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
			})
			testutil.FailErr(t, "arm worker wait", err)
			parked, err := queue.Park(t.Context(), claimed)
			testutil.FailErr(t, "park worker", err)
			if !parked {
				t.Fatal("worker claim was not parked")
			}
			if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusWaiting {
				t.Fatalf("parked task = %+v", task)
			}

			ready, err := queue.ResumeReadyWaits(t.Context())
			testutil.FailErr(t, "retain unfinished worker wait", err)
			if ready != 0 {
				t.Fatalf("unfinished worker resumed: %d", ready)
			}
			won, err := waits.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{Kind: "process_done", Handles: []string{"command-1"}})
			testutil.FailErr(t, "resolve worker wait", err)
			if !won {
				t.Fatal("worker wait resolution lost")
			}
			resumed, err := queue.ResumeReadyWaits(t.Context())
			testutil.FailErr(t, "resume ready worker waits", err)
			if resumed != 1 {
				t.Fatalf("resumed workers = %d, want 1", resumed)
			}
			if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusPending {
				t.Fatalf("resumed task = %+v", task)
			}

			leaseID, winner, ok, err := waits.PendingWorkerResume(t.Context(), jobID)
			testutil.FailErr(t, "read worker wait result", err)
			if !ok || leaseID != lease.ID || winner.Kind != "process_done" || len(winner.Handles) != 1 || winner.Handles[0] != "command-1" {
				t.Fatalf("winner = %+v ok=%v", winner, ok)
			}
			testutil.FailErr(t, "mark worker wait result delivered", waits.MarkResumeDelivered(t.Context(), leaseID))
			_, _, ok, err = waits.PendingWorkerResume(t.Context(), jobID)
			testutil.FailErr(t, "read worker wait result again", err)
			if ok {
				t.Fatal("worker wait result delivered twice")
			}
		})
	}
}

func TestSQLQueueExpiresWorkerWaitDeadlineAtomically(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "wait", Brief: "Wait", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue timeout worker", err)
	testutil.FailErr(t, "bind timeout child", queue.SetChildSessionID(t.Context(), jobID, "child-1"))
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim timeout worker", err)
	waits := &awaitstore.Store{DB: database}
	_, err = waits.Arm(t.Context(), awaitstore.Lease{
		SessionID: "child-1", RootSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		WorkerJobID: jobID, ToolCallID: "wait-call", ProfileID: "implement",
		Deadline: time.Now().UTC().Add(-time.Second),
	})
	testutil.FailErr(t, "arm expired worker wait", err)
	parked, err := queue.Park(t.Context(), claimed)
	testutil.FailErr(t, "park timeout worker", err)
	if !parked {
		t.Fatal("timeout worker was not parked")
	}
	resumed, err := queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "expire worker wait", err)
	if resumed != 1 {
		t.Fatalf("resumed workers = %d, want 1", resumed)
	}
	_, winner, ok, err := waits.PendingWorkerResume(t.Context(), jobID)
	testutil.FailErr(t, "read timeout winner", err)
	if !ok || winner.Kind != "timer" {
		t.Fatalf("timeout winner = %+v ok=%v", winner, ok)
	}
}

// A worker may wait as often as it needs: only attempts that failed count
// against its budget and lengthen the pause before the next.
func TestWaitsDoNotSpendAttempts(t *testing.T) {
	outage := &failure.ProviderServerError{ProviderID: "route", Status: 502}
	for failed := 0; failed < maxWorkerExecutionAttempts; failed++ {
		pauses := map[int]int64{}
		for _, waits := range []int{0, 2, 5} {
			t.Run(fmt.Sprintf("%d failed, %d waits", failed, waits), func(t *testing.T) {
				queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent", "child")
				now := time.Now()
				queue.store.now = func() time.Time { return now }
				leases := &awaitstore.Store{DB: queue.store.db}
				id := enqueueCancellationWorker(t, queue)
				testutil.FailErr(t, "bind child", queue.SetChildSessionID(t.Context(), id, "child"))
				for range failed {
					_, err := queue.Retry(t.Context(), claimCancellationWorker(t, queue), errors.New("transient"))
					testutil.FailErr(t, "retry", err)
				}
				for wait := range waits {
					task := claimCancellationWorker(t, queue)
					condition := awaitstore.Condition{Kind: "process_done", Handles: []string{"command"}}
					lease, err := leases.Arm(t.Context(), awaitstore.Lease{SessionID: "child", RootSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
						WorkerJobID: id, ToolCallID: fmt.Sprintf("wait-%d", wait), ProfileID: "implement", Conditions: []awaitstore.Condition{condition}})
					testutil.FailErr(t, "arm wait", err)
					_, err = queue.Park(t.Context(), task)
					testutil.FailErr(t, "park", err)
					_, err = leases.SettleLease(t.Context(), lease.ID, "resolved", condition)
					testutil.FailErr(t, "settle wait", err)
					resumed, err := queue.ResumeReadyWaits(t.Context())
					testutil.FailErr(t, "resume", err)
					if resumed != 1 {
						t.Fatalf("resumed %d", resumed)
					}
				}
				_, returned, err := settleFailedClaim(t.Context(), queue, queue.reads, claimCancellationWorker(t, queue), outage, func() error { return nil })
				testutil.FailErr(t, "settle failed claim", err)
				if want := failed < maxWorkerExecutionAttempts-1; returned != want {
					t.Fatalf("returned to the queue: %v, want %v", returned, want)
				}
				if !returned {
					return
				}
				job, _ := queue.reads.Get(id)
				// Whole pauses compare; the jitter below two seconds is per claim.
				pauses[waits] = (job.Failure.RetryNotBeforeMs - now.UnixMilli()) / 10_000
				if pauses[waits] != pauses[0] {
					t.Fatalf("pause %d0 s, without waits %d0 s", pauses[waits], pauses[0])
				}
			})
		}
	}
}

func TestSQLQueueCanceledWaitCannotResume(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "wait for service", Brief: "Wait for service",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue waiting worker", err)
	testutil.FailErr(t, "bind waiting child session", queue.SetChildSessionID(t.Context(), jobID, "child-1"))
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim waiting worker", err)

	waits := &awaitstore.Store{DB: database}
	lease, err := waits.Arm(t.Context(), awaitstore.Lease{
		SessionID: "child-1", RootSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		WorkerJobID: jobID, ToolCallID: "wait-call", ProfileID: "implement",
		Deadline:   time.Now().UTC().Add(time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "port_ready", Host: "localhost", Port: 8080}},
	})
	testutil.FailErr(t, "arm worker wait", err)
	parked, err := queue.Park(t.Context(), claimed)
	testutil.FailErr(t, "park worker", err)
	if !parked {
		t.Fatal("worker claim was not parked")
	}
	if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusWaiting {
		t.Fatalf("parked task = %+v", task)
	}

	interrupted := false
	queue.SetRunningCancel(func(context.Context, string) error { interrupted = true; return nil })
	testutil.FailErr(t, "cancel parked worker", queue.Cancel(t.Context(), jobID, &api.WorkerResult{Status: "canceled"}))
	if !interrupted {
		t.Fatal("parked worker resources were not interrupted")
	}
	won, err := waits.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{Kind: "port_ready", Host: "localhost", Port: 8080})
	testutil.FailErr(t, "deliver late wake", err)
	if won {
		t.Fatal("late event settled a canceled worker wait")
	}
	resumed, err := queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "check canceled wait resume", err)
	if resumed != 0 {
		t.Fatalf("canceled worker resumed %d times", resumed)
	}
	if task, ok := queue.reads.Get(jobID); !ok || task.Status != api.WorkerStatusCanceled {
		t.Fatalf("canceled worker = %+v", task)
	}
}

// A worker that waits is parked, not prompted again, when the attempt that
// began its wait could not read it.
func TestAWaitingWorkerIsNotPromptedAgainAfterAFailedRead(t *testing.T) {
	database := &testdbfixture.FailOnce{Handle: testdbfixture.Open(t, "store.db")}
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "wait for service", Brief: "Wait for service",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue the worker", err)
	waits := &awaitstore.Store{DB: database}
	runner := &fakePromptRunner{prompt: func(ctx context.Context, sessionID, _ string) (*promptresult.Result, error) {
		_, err := waits.Arm(ctx, awaitstore.Lease{
			SessionID: sessionID, RootSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID, WorkerJobID: jobID,
			ToolCallID: "wait-call", ProfileID: "implement", Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}},
		})
		database.Arm("wait_leases", 1)
		return &promptresult.Result{MessageID: "msg-1"}, err
	}}
	executor := newTestWorkerExecutor(t, runner)
	executor.ChildSessions, executor.Waits = queue, waits
	attempt := func() (api.WorkerResult, error) {
		claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
		testutil.FailErr(t, "claim the worker", err)
		result, err := executor.Execute(t.Context(), *claimed, WorkerRunContext{ProjectDir: "/p"})
		if err != nil {
			_, _, settleErr := settleFailedClaim(t.Context(), queue, queue.reads, claimed, err, func() error { return nil })
			testutil.FailErr(t, "settle the attempt", settleErr)
		}
		return result, err
	}
	if _, err := attempt(); !testdbfixture.IsArmedFailure(err) {
		t.Fatalf("the first attempt ended with %v", err)
	}
	result, err := attempt()
	testutil.FailErr(t, "run the second attempt", err)
	if result.Status != string(api.WorkerStatusWaiting) || len(runner.promptCalls) != 1 {
		t.Fatalf("after %d prompts the worker is %q", len(runner.promptCalls), result.Status)
	}
}

type parkingExecutor struct{}

func (parkingExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	return api.WorkerResult{Status: string(api.WorkerStatusWaiting), Response: "parked"}, nil
}

func (parkingExecutor) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

// askedWaitLoop notes how the queue's jobs stand each time it is asked for endings.
type askedWaitLoop struct{ asked func() }

func (l askedWaitLoop) AskAgain(context.Context)             { l.asked() }
func (askedWaitLoop) StopCommands(context.Context, []string) {}
func (askedWaitLoop) Resumed(context.Context, []string)      {}

// The poller asks which waits are over once a job's parked state is stored, so
// an instruction that came before it is not left to the next maintenance.
func TestPollerAsksForReadyWaitsOnceAJobIsParked(t *testing.T) {
	queue := newTestQueue(t, 1, testdbseed.DefaultProjectID, "parent")
	poller := NewLocalWorkerPoller(queue, queue.reads, parkingExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		Prompt: "wait", Brief: "Wait", AgentType: "implementer", ParentSessionID: "parent",
		ProjectID: testdbseed.DefaultProjectID, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	var seen []api.WorkerStatus
	queue.SetWaitLoop(askedWaitLoop{asked: func() {
		if task, found, err := queue.reads.ReadTask(t.Context(), jobID); err == nil && found {
			seen = append(seen, task.Status)
		}
	}})
	poller.claimAvailable(t.Context())
	poller.inflight.Wait()
	if len(seen) != 1 || seen[0] != api.WorkerStatusWaiting {
		t.Fatalf("asked with the job %v, want once and waiting", seen)
	}
}
