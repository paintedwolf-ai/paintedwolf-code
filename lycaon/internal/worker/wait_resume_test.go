package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

// A paused run holds each job that comes back from its wait, however the wait
// ended, and hears of every one.
func TestAPausedRunHearsOfWorkersBackFromTheirWaits(t *testing.T) {
	database := testdbfixture.Open(t, "wait_resume_paused.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	now := timelayout.Format(time.Now().UTC())
	_, err := database.ExecContext(t.Context(), `INSERT INTO workflow_runs (id, session_id, project_id, workflow_id, workflow_version, status, current_phase, holds_workers, created_at, updated_at)
		VALUES ('run', 'parent', ?, 'test', '1', 'paused', 'work', 1, ?, ?)`, testdbseed.DefaultProjectID, now, now)
	testutil.FailErr(t, "insert paused run", err)
	queue := NewSQLServices(database, 3).Queue
	waits := &awaitstore.Store{DB: database}
	records := workerrecords.New(database)
	held := map[string]string{}
	queue.SetOnJobHeldByPause(func(_ context.Context, jobID, runID string) error {
		held[jobID] = runID
		return nil
	})

	want := map[string]string{}
	for child, end := range map[string]struct {
		deadline time.Duration
		finish   func(jobID string, lease awaitstore.Lease)
	}{
		"expired": {deadline: -time.Second, finish: func(string, awaitstore.Lease) {}},
		"instructed": {deadline: time.Minute, finish: func(jobID string, _ awaitstore.Lease) {
			seedUnreadInstruction(t, records, "parent", "instructed", jobID)
		}},
		"resolved": {deadline: time.Minute, finish: func(_ string, lease awaitstore.Lease) {
			_, err := waits.SettleLease(t.Context(), lease.ID, "resolved", awaitstore.Condition{Kind: "process_done"})
			testutil.FailErr(t, "resolve wait", err)
		}},
	} {
		insertChildSession(t, database, "parent", child)
		jobID, lease := parkWorkerOnWait(t, queue, waits, "parent", child, time.Now().UTC().Add(end.deadline), nil)
		_, err := database.ExecContext(t.Context(), `UPDATE worker_jobs SET workflow_run_id = 'run' WHERE id = ?`, jobID)
		testutil.FailErr(t, "bind job to run", err)
		end.finish(jobID, lease)
		want[jobID] = "run"
	}
	_, err = queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "resume waits", err)
	if !maps.Equal(held, want) {
		t.Fatalf("run heard of held jobs %v, want %v", held, want)
	}
	for jobID := range want {
		if got := jobStatus(t, queue, jobID); got != api.WorkerStatusHeld {
			t.Fatalf("job %s = %s, want held", jobID, got)
		}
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

type recordingWaitLoop struct {
	stopped []string
	resumed []string
}

func (*recordingWaitLoop) AskAgain(context.Context) {}
func (l *recordingWaitLoop) StopCommands(_ context.Context, ids []string) {
	l.stopped = append(l.stopped, ids...)
}
func (l *recordingWaitLoop) Resumed(_ context.Context, ids []string) {
	l.resumed = append(l.resumed, ids...)
}

type recordingJobOutbox struct {
	workerIDs []string
}

func (o *recordingJobOutbox) EnqueueTx(_ context.Context, _ *sql.Tx, _ api.EventTopic, _ events.PublishKey, data any) error {
	if ev, ok := data.(api.WorkerEvent); ok {
		o.workerIDs = append(o.workerIDs, ev.WorkerID)
	}
	return nil
}

func (*recordingJobOutbox) Notify() {}

func parkWorkerOnWait(t *testing.T, queue *SQLQueue, waits *awaitstore.Store, parentID, childID string, deadline time.Time, conds []awaitstore.Condition) (string, awaitstore.Lease) {
	t.Helper()
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: parentID, ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "wait", Brief: "Wait",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	testutil.FailErr(t, "bind child", queue.SetChildSessionID(t.Context(), jobID, childID))
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim worker", err)
	lease, err := waits.Arm(t.Context(), awaitstore.Lease{
		SessionID: childID, RootSessionID: parentID, ProjectID: testdbseed.DefaultProjectID,
		WorkerJobID: jobID, ToolCallID: "wait-" + childID, ProfileID: "implement",
		Deadline: deadline, Conditions: conds,
	})
	testutil.FailErr(t, "arm wait", err)
	parked, err := queue.Park(t.Context(), claimed)
	testutil.FailErr(t, "park worker", err)
	if !parked {
		t.Fatalf("worker %s was not parked", jobID)
	}
	return jobID, lease
}

func insertChildSession(t *testing.T, database db.Handle, parentID, childID string) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := database.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, 'implementer', ?, ?, ?, ?, NULL)`,
		childID, testdbseed.DefaultProjectID, parentID, now, now, now, parentID)
	testutil.FailErr(t, "insert child session "+childID, err)
}

func seedUnreadInstruction(t *testing.T, records *workerrecords.Store, parentID, childID, jobID string) {
	t.Helper()
	coord := workerrecords.Actor{SessionID: parentID, Role: workerrecords.RoleCoordinator, PrincipalID: parentID}
	rec, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-" + childID}, workerrecords.WorkerSpec{
		Name: "cmd-" + childID, AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker record", err)
	_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "round-" + childID}, rec.WorkerID, workerrecords.RoundSpec{
		JobID: jobID, ExecutionTarget: string(api.ExecutionTargetLocal), Instruction: "initial",
	})
	testutil.FailErr(t, "start round", err)
	_, err = records.AppendMessage(t.Context(), coord, workerrecords.Op{ID: "msg-" + childID}, rec.WorkerID, workerrecords.MessageSpec{
		Body: "stop waiting",
	})
	testutil.FailErr(t, "send instruction", err)
}

// One unreadable job does not keep other chats' workers parked or stop their
// commands from being interrupted; after repair it resumes on a later pass.
func TestResumeReadyWaitsLeavesOutDamagedJobAcrossPasses(t *testing.T) {
	database := testdbfixture.Open(t, "wait_resume_damaged.db")
	for _, id := range []string{"parent-1", "parent-2", "child-bad", "child-good"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	insertChildSession(t, database, "parent-2", "child-cmd")
	queue := NewSQLServices(database, 4).Queue
	outbox := &recordingJobOutbox{}
	queue.store.SetEventOutbox(outbox)
	loop := &recordingWaitLoop{}
	queue.SetWaitLoop(loop)
	waits := &awaitstore.Store{DB: database}
	records := workerrecords.New(database)

	expired := time.Now().UTC().Add(-time.Second)
	future := time.Now().UTC().Add(time.Minute)
	badJob, badLease := parkWorkerOnWait(t, queue, waits, "parent-1", "child-bad", expired, nil)
	goodJob, _ := parkWorkerOnWait(t, queue, waits, "parent-2", "child-good", expired, nil)
	cmdJob, _ := parkWorkerOnWait(t, queue, waits, "parent-2", "child-cmd", future, []awaitstore.Condition{{Kind: awaitstore.ConditionProgramDone, ProgramID: "cmd-1"}})
	seedUnreadInstruction(t, records, "parent-2", "child-cmd", cmdJob)
	outbox.workerIDs = nil

	var storedCreatedAt string
	testutil.FailErr(t, "read created_at", database.QueryRowContext(t.Context(), `SELECT created_at FROM worker_jobs WHERE id = ?`, badJob).Scan(&storedCreatedAt))
	_, err := database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = 'damaged' WHERE id = ?`, badJob)
	testutil.FailErr(t, "damage bad job", err)

	entries := errorEntries(t, badJob)
	resumed, err := queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "pass 1", err)
	if resumed != 1 {
		t.Fatalf("pass 1 resumed=%d, want 1", resumed)
	}
	if !slices.Equal(loop.resumed, []string{"child-good"}) {
		t.Fatalf("pass 1 loop.resumed=%v, want [child-good]", loop.resumed)
	}
	if !slices.Equal(loop.stopped, []string{"child-cmd"}) {
		t.Fatalf("pass 1 loop.stopped=%v, want [child-cmd]", loop.stopped)
	}
	if !slices.Equal(outbox.workerIDs, []string{goodJob}) {
		t.Fatalf("pass 1 outbox=%v, want [%s]", outbox.workerIDs, goodJob)
	}
	if got := jobStatus(t, queue, goodJob); got != api.WorkerStatusPending {
		t.Fatalf("goodJob status=%s, want pending", got)
	}
	var badStatus, badLeaseStatus string
	testutil.FailErr(t, "read bad job status", database.QueryRowContext(t.Context(), `SELECT status FROM worker_jobs WHERE id = ?`, badJob).Scan(&badStatus))
	testutil.FailErr(t, "read bad lease status", database.QueryRowContext(t.Context(), `SELECT status FROM wait_leases WHERE id = ?`, badLease.ID).Scan(&badLeaseStatus))
	if badStatus != string(api.WorkerStatusWaiting) || badLeaseStatus != "armed" {
		t.Fatalf("damaged job rolled back to status=%q lease=%q, want waiting/armed", badStatus, badLeaseStatus)
	}

	// Pass 2 while still damaged: still left out, logged once.
	resumed, err = queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "pass 2", err)
	if resumed != 0 {
		t.Fatalf("pass 2 resumed=%d, want 0", resumed)
	}
	if entries() != 1 {
		t.Fatalf("two passes logged %d entries, want 1", entries())
	}

	// Repair and run pass 3: the repaired job now settles and resumes.
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ? WHERE id = ?`, storedCreatedAt, badJob)
	testutil.FailErr(t, "repair bad job", err)
	resumed, err = queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "pass 3", err)
	if resumed != 1 {
		t.Fatalf("pass 3 resumed=%d, want 1", resumed)
	}
	if got := jobStatus(t, queue, badJob); got != api.WorkerStatusPending {
		t.Fatalf("repaired badJob status=%s, want pending", got)
	}
	if !slices.Equal(loop.resumed, []string{"child-good", "child-bad"}) {
		t.Fatalf("pass 3 loop.resumed=%v, want [child-good child-bad]", loop.resumed)
	}
	if !slices.Equal(outbox.workerIDs, []string{goodJob, badJob}) {
		t.Fatalf("pass 3 outbox=%v, want [%s %s]", outbox.workerIDs, goodJob, badJob)
	}
}

// A damaged dependent leaves its event out while its healthy predecessor still
// resumes and other chats' commands are still stopped.
func TestResumeReadyWaitsResumesHealthyPredecessorWhenDependentIsDamaged(t *testing.T) {
	database := testdbfixture.Open(t, "wait_resume_damaged_dep.db")
	for _, id := range []string{"parent-1", "parent-2", "child-pred"} {
		testdbseed.InsertSession(t, database, id, testdbseed.DefaultProjectID)
	}
	insertChildSession(t, database, "parent-2", "child-cmd")
	queue := NewSQLServices(database, 4).Queue
	outbox := &recordingJobOutbox{}
	queue.store.SetEventOutbox(outbox)
	loop := &recordingWaitLoop{}
	queue.SetWaitLoop(loop)
	waits := &awaitstore.Store{DB: database}
	records := workerrecords.New(database)

	expired := time.Now().UTC().Add(-time.Second)
	future := time.Now().UTC().Add(time.Minute)
	predJob, _ := parkWorkerOnWait(t, queue, waits, "parent-1", "child-pred", expired, nil)
	depJob, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "after pred", Brief: "After pred",
		ExecutionTarget: api.ExecutionTargetLocal, AfterWorkers: []string{predJob},
	})
	testutil.FailErr(t, "enqueue dependent", err)
	cmdJob, _ := parkWorkerOnWait(t, queue, waits, "parent-2", "child-cmd", future, []awaitstore.Condition{{Kind: awaitstore.ConditionProgramDone, ProgramID: "cmd-1"}})
	seedUnreadInstruction(t, records, "parent-2", "child-cmd", cmdJob)
	outbox.workerIDs = nil

	var storedCreatedAt string
	testutil.FailErr(t, "read dep created_at", database.QueryRowContext(t.Context(), `SELECT created_at FROM worker_jobs WHERE id = ?`, depJob).Scan(&storedCreatedAt))
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = 'damaged' WHERE id = ?`, depJob)
	testutil.FailErr(t, "damage dependent", err)

	entries := errorEntries(t, depJob)
	resumed, err := queue.ResumeReadyWaits(t.Context())
	testutil.FailErr(t, "pass 1 with damaged dependent", err)
	if resumed != 1 {
		t.Fatalf("pass 1 resumed=%d, want 1", resumed)
	}
	if got := jobStatus(t, queue, predJob); got != api.WorkerStatusPending {
		t.Fatalf("predJob status=%s, want pending", got)
	}
	if !slices.Equal(loop.resumed, []string{"child-pred"}) {
		t.Fatalf("loop.resumed=%v, want [child-pred]", loop.resumed)
	}
	if !slices.Equal(loop.stopped, []string{"child-cmd"}) {
		t.Fatalf("loop.stopped=%v, want [child-cmd]", loop.stopped)
	}
	if !slices.Equal(outbox.workerIDs, []string{predJob}) {
		t.Fatalf("outbox=%v, want [%s] only (dependent event left out)", outbox.workerIDs, predJob)
	}
	if entries() != 1 {
		t.Fatalf("damaged dependent logged %d entries, want 1", entries())
	}

	// Pass 2 after repair: dependent is readable again.
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ? WHERE id = ?`, storedCreatedAt, depJob)
	testutil.FailErr(t, "repair dependent", err)
	if got := jobStatus(t, queue, depJob); got != api.WorkerStatusPending {
		t.Fatalf("repaired depJob status=%s, want pending", got)
	}
}
