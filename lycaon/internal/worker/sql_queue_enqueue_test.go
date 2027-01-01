package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSQLQueueEnqueueReturnsJobID(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	testdbseed.InsertSession(t, sqlDB, "parent-1", testdbseed.DefaultProjectID)
	q := NewSQLServices(sqlDB, 2).Queue
	id, err := q.EnqueueWithProjectID(context.Background(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1",
		ProjectID:       testdbseed.DefaultProjectID,
		AgentType:       "implementer",
		Prompt:          "do work",
		Brief:           "Do work",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "q.EnqueueWithProjectID failed", err)
	if id == "" {
		t.Fatal("Enqueue returned empty job id")
	}
	select {
	case <-q.Wakes().Runnable:
	default:
		t.Fatal("committed enqueue did not wake the local claimer")
	}
	got, ok := q.reads.Get(id)
	if !ok || got.ID != id {
		t.Fatalf("Get(%q) = %#v ok=%v", id, got, ok)
	}
}

func TestReadTaskSeparatesAbsentRowFromReadFailure(t *testing.T) {
	q := newTestQueue(t, 1, testdbseed.DefaultProjectID)
	task, found, err := q.reads.ReadTask(t.Context(), "absent")
	if err != nil || found || task != nil {
		t.Fatalf("absent task=%v found=%t err=%v", task, found, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	task, found, err = q.reads.ReadTask(ctx, "absent")
	if !errors.Is(err, context.Canceled) || found || task != nil {
		t.Fatalf("canceled task=%v found=%t err=%v", task, found, err)
	}
}

func TestReadTaskPreservesHydrationFailure(t *testing.T) {
	project := testdbseed.DefaultProjectID
	q := newTestQueue(t, 1, project, "parent")
	id, err := q.EnqueueWithProjectID(t.Context(), project, api.WorkerTask{
		ParentSessionID: "parent", AgentType: "code-reviewer", Prompt: "Review.", Brief: "Review.",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue review job", err)
	task, found, err := q.reads.ReadTask(t.Context(), id)
	if err != nil || !found || task == nil || task.ID != id || task.EffectiveScope().IsWrite() {
		t.Fatalf("persisted review task found=%t err=%v", found, err)
	}
	_, err = q.store.db.ExecContext(t.Context(), "UPDATE worker_jobs SET created_at = ? WHERE id = ?", "invalid timestamp", id)
	testutil.FailErr(t, "set unreadable creation time", err)
	task, found, err = q.reads.ReadTask(t.Context(), id)
	var parseErr *time.ParseError
	if !errors.As(err, &parseErr) || found || task != nil {
		t.Fatalf("task with unreadable timestamp found=%t err=%v", found, err)
	}
}

func TestSQLQueuePublishEnqueuedWakesClaimer(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "store.db")

	q := NewSQLServices(sqlDB, 1).Queue
	q.PublishEnqueued(t.Context(), "job-1")
	select {
	case <-q.Wakes().Runnable:
	default:
		t.Fatal("published enqueue did not wake the claimer")
	}
}

func TestSQLQueuePersistsOutcomeDeliveryAcknowledgement(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "do work", Brief: "Do work",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{
		ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker", err)
	completed, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete"})
	testutil.FailErr(t, "complete worker", err)
	if !completed {
		t.Fatal("current claim did not complete worker")
	}

	reopened := NewSQLServices(database, 1).Queue
	pending, err := reopened.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending outcomes", err)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending outcomes = %+v", pending)
	}
	testutil.FailErr(t, "acknowledge outcome", reopened.MarkOutcomeDelivered(t.Context(), id))
	pending, err = NewSQLServices(database, 1).Queue.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list acknowledged outcomes", err)
	if len(pending) != 0 {
		t.Fatalf("pending outcomes after acknowledgement = %+v", pending)
	}
}

func TestSQLQueueDecisionSuspendsWithoutTerminalResult(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	queue := NewSQLServices(database, 1).Queue
	id, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "ask", Brief: "Ask",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue worker", err)
	claimed, err := queue.ClaimNext(t.Context(), ClaimRequest{
		ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker", err)

	testdbseed.InsertChildSession(t, database, "child-1", "parent-1")
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET child_session_id = ? WHERE id = ?`, "child-1", id)
	testutil.FailErr(t, "bind child", err)
	testdbseed.InsertWorkerRound(t, database, id)
	if _, putErr := sessiondecisions.NewSQL(database).Put(t.Context(), api.WorkerDecisionRequest{ChildSessionID: "child-1", WorkerID: id, Question: "Choose", Options: []string{"A", "B"}}); putErr != nil {
		testutil.FailErr(t, "record decision", putErr)
	}
	won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{Status: "needs_decision", Summary: "choose"})
	testutil.FailErr(t, "suspend worker", err)
	if !won {
		t.Fatal("decision suspension lost its claim")
	}
	task, ok := queue.reads.Get(id)
	if !ok || task.Status != api.WorkerStatusHeld {
		t.Fatalf("decision task = %+v want held", task)
	}
	var results int
	testutil.FailErr(t, "count terminal results", database.QueryRowContext(
		t.Context(), `SELECT COUNT(*) FROM worker_results WHERE worker_job_id = ?`, id,
	).Scan(&results))
	if results != 0 {
		t.Fatalf("terminal results = %d want 0", results)
	}
	var attemptStatus string
	testutil.FailErr(t, "read attempt status", database.QueryRowContext(
		t.Context(), `SELECT status FROM worker_attempts WHERE worker_job_id = ?`, id,
	).Scan(&attemptStatus))
	if attemptStatus != "suspended" {
		t.Fatalf("attempt status = %q want suspended", attemptStatus)
	}
	pending, err := queue.reads.ListPendingOutcomes(t.Context())
	testutil.FailErr(t, "list pending checkpoint", err)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatalf("pending checkpoints = %+v", pending)
	}
}

func newTestQueue(t testing.TB, maxRunning int, projectID string, sessionIDs ...string) *SQLQueue {
	t.Helper()
	database := testdbfixture.Open(t, "workers.db")
	testdbseed.InsertProject(t, database, projectID)
	for _, id := range sessionIDs {
		testdbseed.InsertSession(t, database, id, projectID)
	}
	return newTestQueueOnDatabase(database, maxRunning)
}

func newTestQueueOnDatabase(database db.Handle, maxRunning int) *SQLQueue {
	queue := NewSQLServices(database, maxRunning).Queue
	root := db.DataDir(database)
	queue.Branches.SetBaselineStore(workspacebaseline.New(database, sourceblob.New(filepath.Join(root, "source-content")), filepath.Join(root, "worker-baselines")))
	return queue
}

func TestInstructWorkerSameCallRetryAfterWriteFailureLeavesOneClaimableRound(t *testing.T) {
	cases := []struct {
		name    string
		trigger string
	}{
		{
			name:    "fail_before_round_insert",
			trigger: `CREATE TEMP TRIGGER fail_inst_write BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'fail round insert'); END;`,
		},
		{
			name:    "fail_before_message_insert",
			trigger: `CREATE TEMP TRIGGER fail_inst_write BEFORE INSERT ON worker_messages BEGIN SELECT RAISE(ABORT, 'fail message insert'); END;`,
		},
		{
			name:    "fail_before_account_insert",
			trigger: `CREATE TEMP TRIGGER fail_inst_write BEFORE INSERT ON worker_result_dispositions BEGIN SELECT RAISE(ABORT, 'fail disposition insert'); END;`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := roundsNewRoundsFixture(t, 4)
			f.insertChildSession(t, "inst-retry-child", "repo-researcher")
			w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-inst-retry"}, workerrecords.WorkerSpec{
				Name: "steady", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "inst-retry-child",
			})
			testutil.FailErr(t, "create steady", err)
			testutil.FailErr(t, "insert round 1 job", f.queue.store.InsertTask(ctx, api.WorkerTask{
				ID: "inst-retry-j1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "inst-retry-child",
				AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
				Prompt: "work", Brief: "work",
			}))
			_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-inst-retry-1"}, w.WorkerID, workerrecords.RoundSpec{
				JobID: "inst-retry-j1", ExecutionTarget: "local",
			})
			testutil.FailErr(t, "admit round 1", err)
			f.settleJobWithCheckpoint(t, "inst-retry-j1", "")

			_, err = f.db.ExecContext(ctx, tc.trigger)
			testutil.FailErr(t, "install trigger", err)

			callID := "same-call-" + tc.name
			args := map[string]any{"worker": "steady", "instructions": "continue with same call"}
			if _, _, err := f.runTool(t, InstructWorkerTool, callID, args, false); err == nil {
				t.Fatalf("%s: first instruct_worker call succeeded despite injected write failure", tc.name)
			}
			var leftovers int
			testutil.FailErr(t, "read jobs after refused round", f.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM worker_jobs WHERE child_session_id = 'inst-retry-child'`).Scan(&leftovers))
			if leftovers != 1 {
				t.Fatalf("refused instruction left %d jobs, want only the first", leftovers)
			}
			_, err = f.db.ExecContext(ctx, `DROP TRIGGER fail_inst_write;`)
			testutil.FailErr(t, "drop trigger", err)

			// Retry with the exact same call ID.
			if _, _, err := f.runTool(t, InstructWorkerTool, callID, args, false); err != nil {
				t.Fatalf("%s: same-call retry failed: %v", tc.name, err)
			}

			rounds, err := f.records.Rounds(ctx, f.coord, w.WorkerID)
			testutil.FailErr(t, "list rounds", err)
			if len(rounds) != 2 {
				t.Fatalf("%s: rounds = %d, want 2", tc.name, len(rounds))
			}

			var totalJobs int
			testutil.FailErr(t, "count jobs", f.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM worker_jobs WHERE child_session_id = 'inst-retry-child'`).Scan(&totalJobs))
			if totalJobs != 2 {
				t.Fatalf("%s: total jobs for child = %d, want 2 (no leftover job from failed write)", tc.name, totalJobs)
			}

			j2, ok := f.queue.reads.Get(rounds[1].JobID)
			if !ok {
				t.Fatalf("%s: round 2 job %s not found", tc.name, rounds[1].JobID)
			}
			if j2.Status != api.WorkerStatusPending {
				t.Fatalf("%s: round 2 job %s status = %q, want %q", tc.name, j2.ID, j2.Status, api.WorkerStatusPending)
			}
			claimed, err := f.queue.ClaimNext(ctx, ClaimRequest{
				ProjectID:       testdbseed.DefaultProjectID,
				ClaimedBy:       "test-runner",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim round 2 job", err)
			if claimed.ID != j2.ID {
				t.Fatalf("%s: claimed job = %s, want %s", tc.name, claimed.ID, j2.ID)
			}
		})
	}
}

func TestTaskStartPostCommitReceiptReadFailureStillReturnsStartedWorker(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)

	var receiptCalls atomic.Int32
	reg := tools.NewDefaultRegistry()
	plan := plantest.New(t, plantest.Deps(f.records))
	testutil.FailErr(t, "register task", RegisterTaskTool(reg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Queue:         f.queue,
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: f.records,
		Reviews:       f.ops,
		Plan:          plan,
		ComposePrompt: testComposePrompt,
		TaskReceipt: func(ctx context.Context, sessionID, callID string) (*api.WorkerTask, error) {
			if receiptCalls.Add(1) == 1 {
				return f.queue.reads.TaskReceipt(ctx, sessionID, callID)
			}
			return nil, errors.New("simulated post-commit receipt read failure")
		},
	}))

	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "rounds-coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "task-post-commit-read-fail"},
		Source: tools.InvocationSource{
			ActiveRootID: "rounds-root",
			Roots:        []projectroot.RootRef{{ID: "rounds-root", Label: "root", Path: f.rootDir, IsPrimary: true}},
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	}
	raw, err := reg.Run(ctx, "task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "scout",
		"brief":      map[string]any{"goal": "inspect the repo", "done_when": []any{"Return grounded results."}},
		"scope":      map[string]any{"mode": "read"},
	}, tctx)
	if err != nil {
		t.Fatalf("task returned error after commit when post-commit receipt read failed (receiptCalls=%d): %v", receiptCalls.Load(), err)
	}
	var out map[string]any
	testutil.FailErr(t, "decode task output", json.Unmarshal([]byte(raw), &out))
	if out["worker"] != "scout" {
		t.Fatalf("task output worker = %v, want scout (raw=%s)", out["worker"], raw)
	}

	var workerCount, jobCount int
	testutil.FailErr(t, "count workers", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers`).Scan(&workerCount))
	testutil.FailErr(t, "count jobs", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobCount))
	if workerCount != 1 || jobCount != 1 {
		t.Fatalf("workers=%d jobs=%d, want 1 and 1 (%s)", workerCount, jobCount, fmt.Sprintf("receiptCalls=%d", receiptCalls.Load()))
	}
}

func TestTaskSameCallRetryAfterWriteFailureLeavesOneClaimableRound(t *testing.T) {
	cases := []struct {
		name    string
		trigger string
	}{
		{
			name:    "fail_before_worker_insert",
			trigger: `CREATE TEMP TRIGGER fail_task_write BEFORE INSERT ON workers BEGIN SELECT RAISE(ABORT, 'fail worker insert'); END;`,
		},
		{
			name:    "fail_before_job_insert",
			trigger: `CREATE TEMP TRIGGER fail_task_write BEFORE INSERT ON worker_jobs BEGIN SELECT RAISE(ABORT, 'fail job insert'); END;`,
		},
		{
			name:    "fail_before_round_insert",
			trigger: `CREATE TEMP TRIGGER fail_task_write BEFORE INSERT ON worker_rounds BEGIN SELECT RAISE(ABORT, 'fail round insert'); END;`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := roundsNewRoundsFixture(t, 4)

			_, err := f.db.ExecContext(ctx, tc.trigger)
			testutil.FailErr(t, "install trigger", err)

			callID := "task-same-call-" + tc.name
			args := map[string]any{
				"agent_type": "repo-researcher",
				"name":       "scout",
				"brief":      map[string]any{"goal": "inspect the repo", "done_when": []any{"Return grounded results."}},
				"scope":      map[string]any{"mode": "read"},
			}
			if _, _, err := f.runTool(t, "task", callID, args, false); err == nil {
				t.Fatalf("%s: first task call succeeded despite injected write failure", tc.name)
			}
			_, err = f.db.ExecContext(ctx, `DROP TRIGGER fail_task_write;`)
			testutil.FailErr(t, "drop trigger", err)

			// Retry with the exact same call ID.
			if _, _, err := f.runTool(t, "task", callID, args, false); err != nil {
				t.Fatalf("%s: same-call retry failed: %v", tc.name, err)
			}

			w, err := f.records.Resolve(ctx, f.coord, "scout")
			testutil.FailErr(t, "resolve scout", err)
			rounds, err := f.records.Rounds(ctx, f.coord, w.ID)
			testutil.FailErr(t, "list rounds", err)
			if len(rounds) != 1 {
				t.Fatalf("%s: rounds = %d, want 1", tc.name, len(rounds))
			}

			var totalJobs int
			testutil.FailErr(t, "count jobs", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&totalJobs))
			if totalJobs != 1 {
				t.Fatalf("%s: total jobs = %d, want 1", tc.name, totalJobs)
			}

			j1, ok := f.queue.reads.Get(rounds[0].JobID)
			if !ok {
				t.Fatalf("%s: round 1 job %s not found", tc.name, rounds[0].JobID)
			}
			if j1.Status != api.WorkerStatusPending {
				t.Fatalf("%s: round 1 job %s status = %q, want %q", tc.name, j1.ID, j1.Status, api.WorkerStatusPending)
			}
			claimed, err := f.queue.ClaimNext(ctx, ClaimRequest{
				ProjectID:       testdbseed.DefaultProjectID,
				ClaimedBy:       "test-runner",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim round 1 job", err)
			if claimed.ID != j1.ID {
				t.Fatalf("%s: claimed job = %s, want %s", tc.name, claimed.ID, j1.ID)
			}
		})
	}
}

type cancelAfterEnqueueQueue struct {
	WorkerQueue
	afterEnqueue func()
}

func (q cancelAfterEnqueueQueue) EnqueueWithTx(
	ctx context.Context,
	projectID string,
	task api.WorkerTask,
	write func(ctx context.Context, prepared api.WorkerTask, hooks TxJobHooks) (string, error),
) (api.WorkerTask, error) {
	stored, err := q.WorkerQueue.EnqueueWithTx(ctx, projectID, task, write)
	if err == nil && q.afterEnqueue != nil {
		q.afterEnqueue()
	}
	return stored, err
}

func TestTaskStartReplayedInsideQueueWithoutSubsequentReadsStillIdentifiesWorker(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)

	args := map[string]any{
		"agent_type": "repo-researcher",
		"name":       "scout",
		"brief":      map[string]any{"goal": "inspect the repo", "done_when": []any{"Return grounded results."}},
		"scope":      map[string]any{"mode": "read"},
	}
	const callID = "n856-same-call"
	firstRaw, firstEffects, err := f.runTool(t, "task", callID, args, false)
	testutil.FailErr(t, "initial task start", err)
	if firstEffects.Dispatch == nil || firstEffects.Dispatch.WorkerID == "" {
		t.Fatalf("initial task dispatch = %+v, want job ID", firstEffects.Dispatch)
	}
	firstJobID := firstEffects.Dispatch.WorkerID

	// Simulate a replay that misses in replayTaskCall, hits the committed receipt
	// inside EnqueueWithTx, and has no subsequent reads available afterwards.
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var receiptCalls atomic.Int32
	reg := tools.NewDefaultRegistry()
	plan := plantest.New(t, plantest.Deps(f.records))
	testutil.FailErr(t, "register task", RegisterTaskTool(reg, TaskToolDeps{Coordination: admissiontest.Allow(),
		Queue:         cancelAfterEnqueueQueue{WorkerQueue: f.queue, afterEnqueue: cancel},
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: f.records,
		Reviews:       f.ops,
		Plan:          plan,
		ComposePrompt: testComposePrompt,
		TaskReceipt: func(context.Context, string, string) (*api.WorkerTask, error) {
			if receiptCalls.Add(1) == 1 {
				return nil, nil
			}
			return nil, errors.New("subsequent receipt read unavailable")
		},
	}))

	secondEffects := &tools.ToolInvocationOut{}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "rounds-coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID},
		Source: tools.InvocationSource{
			ActiveRootID: "rounds-root",
			Roots:        []projectroot.RootRef{{ID: "rounds-root", Label: "root", Path: f.rootDir, IsPrimary: true}},
		},
		Effects: tools.InvocationEffects{Out: secondEffects},
	}
	secondRaw, err := reg.Run(callCtx, "task", args, tctx)
	if err != nil {
		t.Fatalf("replayed task call returned error when subsequent reads were unavailable: %v", err)
	}
	var firstOut, secondOut map[string]any
	testutil.FailErr(t, "decode first output", json.Unmarshal([]byte(firstRaw), &firstOut))
	testutil.FailErr(t, "decode second output", json.Unmarshal([]byte(secondRaw), &secondOut))
	if secondOut["worker"] != "scout" {
		t.Fatalf("replayed task output worker = %v, want scout (raw=%s)", secondOut["worker"], secondRaw)
	}
	if secondOut["workspace_kind"] != firstOut["workspace_kind"] {
		t.Fatalf("replayed task workspace_kind = %v, want %v (raw=%s)", secondOut["workspace_kind"], firstOut["workspace_kind"], secondRaw)
	}
	if secondEffects.Dispatch == nil || secondEffects.Dispatch.WorkerID != firstJobID {
		t.Fatalf("replayed task dispatch = %+v, want job %s", secondEffects.Dispatch, firstJobID)
	}
	var workerCount, jobCount int
	testutil.FailErr(t, "count workers", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers`).Scan(&workerCount))
	testutil.FailErr(t, "count jobs", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobCount))
	if workerCount != 1 || jobCount != 1 {
		t.Fatalf("workers=%d jobs=%d, want 1 and 1", workerCount, jobCount)
	}
}

func TestInstructWorkerRefusesOrphanSourceJobWithoutCommittedOperation(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	f.insertChildSession(t, "orphan-inst-child", "repo-researcher")
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-orphan-inst"}, workerrecords.WorkerSpec{
		Name: "steady", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "orphan-inst-child",
	})
	testutil.FailErr(t, "create steady", err)
	testutil.FailErr(t, "insert round 1 job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "orphan-inst-j1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "orphan-inst-child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "work", Brief: "work",
	}))
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-orphan-inst-1"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "orphan-inst-j1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	f.settleJobWithCheckpoint(t, "orphan-inst-j1", "")

	const callID = "orphan-inst-call"
	args := map[string]any{"worker": "steady", "instructions": "continue after interrupted two-step start"}
	digest, err := instructArgsDigest(args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "rounds-coord"}})
	testutil.FailErr(t, "compute instruct digest", err)

	// Seed a durable orphan job matching the call's source_tool_call_id and digest,
	// with no worker_rounds row and no committed worker_operations row.
	testutil.FailErr(t, "insert orphan source job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "orphan-inst-j2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "orphan-inst-child",
		AgentType: "repo-researcher", Status: api.WorkerStatusPending, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "continue after interrupted two-step start", Brief: "continue",
		SourceCall: api.WorkerSourceCall{ID: callID, ArgsDigest: digest},
	}))

	raw, effects, err := f.runTool(t, InstructWorkerTool, callID, args, false)
	if err == nil {
		t.Fatalf("instruct_worker invented success on orphan source job without committed operation: raw=%s effects=%+v", raw, effects)
	}
	if effects.Instruction != nil || effects.Dispatch != nil {
		t.Fatalf("refused orphan instruct populated caller effects: instruction=%+v dispatch=%+v", effects.Instruction, effects.Dispatch)
	}
}

func TestInstructWorkerSameCallReplayPreservesFullOperationReceiptAndEffects(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	f.insertChildSession(t, "replay-inst-child", "repo-researcher")
	w, err := f.records.CreateWorker(ctx, f.coord, workerrecords.Op{ID: "create-replay-inst"}, workerrecords.WorkerSpec{
		Name: "steady", AgentType: "repo-researcher", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "replay-inst-child",
	})
	testutil.FailErr(t, "create steady", err)
	testutil.FailErr(t, "insert round 1 job", f.queue.store.InsertTask(ctx, api.WorkerTask{
		ID: "replay-inst-j1", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: "rounds-coord", ChildSessionID: "replay-inst-child",
		AgentType: "repo-researcher", Status: api.WorkerStatusRunning, ExecutionTarget: api.ExecutionTargetLocal,
		Prompt: "work", Brief: "work",
	}))
	_, err = f.records.AdmitRound(ctx, f.coord, workerrecords.Op{ID: "admit-replay-inst-1"}, w.WorkerID, workerrecords.RoundSpec{
		JobID: "replay-inst-j1", ExecutionTarget: "local",
	})
	testutil.FailErr(t, "admit round 1", err)
	handle := f.settleJobWithCheckpoint(t, "replay-inst-j1", "")

	var accounted []string
	f.ops.Accounted = func(_ string, jobIDs []string) {
		accounted = append(accounted, jobIDs...)
	}

	const callID = "replay-inst-call"
	args := map[string]any{"worker": "steady", "instructions": "continue with full receipt"}
	firstRaw, firstEffects, err := f.runTool(t, InstructWorkerTool, callID, args, false)
	testutil.FailErr(t, "first instruct_worker", err)
	secondRaw, secondEffects, err := f.runTool(t, InstructWorkerTool, callID, args, false)
	testutil.FailErr(t, "replayed instruct_worker", err)

	if firstRaw != secondRaw {
		t.Fatalf("replayed instruct output mismatch:\nfirst:  %s\nsecond: %s", firstRaw, secondRaw)
	}
	if firstEffects.Instruction == nil || secondEffects.Instruction == nil || *firstEffects.Instruction != *secondEffects.Instruction {
		t.Fatalf("instruction effects mismatch: first=%+v second=%+v", firstEffects.Instruction, secondEffects.Instruction)
	}
	if firstEffects.Instruction.Round != 2 || firstEffects.Instruction.InstructionSeq <= 0 {
		t.Fatalf("instruction receipt = %+v, want round 2 and positive instruction_seq", firstEffects.Instruction)
	}
	if firstEffects.Dispatch == nil || secondEffects.Dispatch == nil || *firstEffects.Dispatch != *secondEffects.Dispatch {
		t.Fatalf("dispatch effects mismatch: first=%+v second=%+v", firstEffects.Dispatch, secondEffects.Dispatch)
	}
	var out map[string]any
	testutil.FailErr(t, "decode instruct output", json.Unmarshal([]byte(secondRaw), &out))
	if out["accounted"] != handle {
		t.Fatalf("replayed accounted = %v, want %s", out["accounted"], handle)
	}
	if len(accounted) != 2 || accounted[0] != "replay-inst-j1" || accounted[1] != "replay-inst-j1" {
		t.Fatalf("accounted callbacks = %v, want [replay-inst-j1 replay-inst-j1]", accounted)
	}
}

type failingOutbox struct {
	base     jobstate.JobEventOutbox
	failNext atomic.Bool
	notifies atomic.Int32
}

func (o *failingOutbox) EnqueueTx(ctx context.Context, tx *sql.Tx, topic api.EventTopic, key events.PublishKey, data any) error {
	if o.failNext.Load() {
		return errors.New("simulated outbox staging failure")
	}
	return o.base.EnqueueTx(ctx, tx, topic, key, data)
}

func (o *failingOutbox) Notify() {
	o.notifies.Add(1)
	o.base.Notify()
}

func TestAtomicWorkerStartsStageOutboxEventBeforeClaimAndRollbackOnStagingFailure(t *testing.T) {
	ctx := t.Context()
	f := roundsNewRoundsFixture(t, 4)
	outbox := &failingOutbox{base: eventoutbox.New(f.db, nil)}
	f.queue.SetEventOutbox(outbox)

	readWorkerEvents := func() []api.WorkerEvent {
		t.Helper()
		rows, err := f.db.QueryContext(ctx, `SELECT data_json FROM event_outbox WHERE topic = 'worker' ORDER BY id`)
		testutil.FailErr(t, "query worker outbox events", err)
		defer func() { _ = rows.Close() }()
		var evs []api.WorkerEvent
		for rows.Next() {
			var raw string
			testutil.FailErr(t, "scan data_json", rows.Scan(&raw))
			var ev api.WorkerEvent
			testutil.FailErr(t, "unmarshal worker event", json.Unmarshal([]byte(raw), &ev))
			evs = append(evs, ev)
		}
		testutil.FailErr(t, "iterate worker outbox events", rows.Err())
		return evs
	}

	// 1. Initial task start stages a worker outbox event BEFORE any claim, with
	// worker identity and round already present, and notifies on commit.
	taskArgs := map[string]any{
		"agent_type": "repo-researcher",
		"name":       "producer",
		"brief":      map[string]any{"goal": "inspect source", "done_when": []any{"Return grounded results."}},
		"scope":      map[string]any{"mode": "read"},
	}
	_, prodEffects, err := f.runTool(t, "task", "outbox-task-1", taskArgs, false)
	testutil.FailErr(t, "start producer task", err)
	prodJobID := prodEffects.Dispatch.WorkerID
	notifiesAfterTask := outbox.notifies.Load()
	if notifiesAfterTask == 0 {
		t.Fatal("outbox Notify was not called after task start commit")
	}
	evs := readWorkerEvents()
	if len(evs) != 1 {
		t.Fatalf("worker outbox events after initial task = %d, want 1", len(evs))
	}
	if evs[0].WorkerID != prodJobID || evs[0].WorkerName != "producer" || evs[0].WorkerRecordID == "" || evs[0].Round != 1 || evs[0].Status != api.WorkerStatusPending {
		t.Fatalf("initial task outbox event = %+v, want pending round 1 for producer (%s)", evs[0], prodJobID)
	}

	// Replaying the same task call must NOT stage an extra outbox event.
	_, _, err = f.runTool(t, "task", "outbox-task-1", taskArgs, false)
	testutil.FailErr(t, "replay producer task", err)
	if got := len(readWorkerEvents()); got != 1 {
		t.Fatalf("worker outbox events after task replay = %d, want 1", got)
	}

	// 2. Dependent task starts (one pending, one paused) stage their own events
	// with dependencies before claim, each pointing to round 1 (prodJobID).
	depArgs := map[string]any{
		"agent_type":    "repo-researcher",
		"name":          "consumer",
		"after_workers": []any{"producer"},
		"brief":         map[string]any{"goal": "consume findings", "done_when": []any{"Return grounded results."}},
		"scope":         map[string]any{"mode": "read"},
	}
	_, depEffects, err := f.runTool(t, "task", "outbox-dep-1", depArgs, false)
	testutil.FailErr(t, "start dependent task", err)
	depJobID := depEffects.Dispatch.WorkerID
	evs = readWorkerEvents()
	if len(evs) != 2 {
		t.Fatalf("worker outbox events after dependent task = %d, want 2", len(evs))
	}
	if evs[1].WorkerID != depJobID || evs[1].WorkerName != "consumer" || evs[1].Round != 1 || len(evs[1].Dependencies) != 1 || evs[1].Dependencies[0].WorkerID != prodJobID {
		t.Fatalf("dependent task outbox event = %+v, want round 1 consumer depending on %s", evs[1], prodJobID)
	}

	pausedArgs := map[string]any{
		"agent_type":    "repo-researcher",
		"name":          "paused-consumer",
		"after_workers": []any{"producer"},
		"brief":         map[string]any{"goal": "consume when resumed", "done_when": []any{"Return grounded results."}},
		"scope":         map[string]any{"mode": "read"},
	}
	_, pausedEffects, err := f.runTool(t, "task", "outbox-dep-paused", pausedArgs, false)
	testutil.FailErr(t, "start paused dependent task", err)
	pausedJobID := pausedEffects.Dispatch.WorkerID
	_, err = f.db.ExecContext(ctx, `UPDATE worker_jobs SET status = 'held', hold_reason = 'pause' WHERE id = ?`, pausedJobID)
	testutil.FailErr(t, "pause dependent job", err)

	// 3. Next round via instruct_worker stages round 2 AND notifies both pending
	// and paused dependents whose stored edge still names round 1 BEFORE claim.
	f.insertChildSession(t, "prod-child", "repo-researcher")
	testutil.FailErr(t, "bind producer child", f.queue.SetChildSessionID(ctx, prodJobID, "prod-child"))
	_, err = f.db.ExecContext(ctx, `UPDATE workers SET child_session_id = 'prod-child' WHERE name = 'producer'`)
	testutil.FailErr(t, "bind worker child", err)
	f.settleJobWithCheckpoint(t, prodJobID, "")
	beforeInstructCount := len(readWorkerEvents())
	notifiesBeforeInstruct := outbox.notifies.Load()

	instArgs := map[string]any{"worker": "producer", "instructions": "do round 2"}
	_, instEffects, err := f.runTool(t, InstructWorkerTool, "outbox-inst-2", instArgs, false)
	testutil.FailErr(t, "instruct producer round 2", err)
	round2JobID := instEffects.Dispatch.WorkerID
	if outbox.notifies.Load() <= notifiesBeforeInstruct {
		t.Fatal("outbox Notify was not called after instruct_worker commit")
	}
	evs = readWorkerEvents()
	instructEvents := evs[beforeInstructCount:]
	countEvent := func(list []api.WorkerEvent, jobID string) []api.WorkerEvent {
		var matched []api.WorkerEvent
		for _, ev := range list {
			if ev.WorkerID == jobID {
				matched = append(matched, ev)
			}
		}
		return matched
	}
	prodR2Evs := countEvent(instructEvents, round2JobID)
	if len(prodR2Evs) != 1 || prodR2Evs[0].WorkerName != "producer" || prodR2Evs[0].Round != 2 || prodR2Evs[0].Status != api.WorkerStatusPending {
		t.Fatalf("round 2 producer outbox events = %+v, want 1 pending round 2 event for %s", prodR2Evs, round2JobID)
	}
	depR2Evs := countEvent(instructEvents, depJobID)
	if len(depR2Evs) != 1 || len(depR2Evs[0].Dependencies) != 1 || depR2Evs[0].Dependencies[0].WorkerID != prodJobID || depR2Evs[0].Dependencies[0].State != api.WorkerDependencyStateWaiting {
		t.Fatalf("pending dependent outbox events on round 2 start = %+v, want 1 event with dependency %s waiting", depR2Evs, prodJobID)
	}
	pausedR2Evs := countEvent(instructEvents, pausedJobID)
	if len(pausedR2Evs) != 1 || len(pausedR2Evs[0].Dependencies) != 1 || pausedR2Evs[0].Dependencies[0].WorkerID != prodJobID || pausedR2Evs[0].Dependencies[0].State != api.WorkerDependencyStateWaiting {
		t.Fatalf("paused dependent outbox events on round 2 start = %+v, want 1 event with dependency %s waiting", pausedR2Evs, prodJobID)
	}

	// Replaying instruct_worker must NOT stage an extra outbox event.
	afterInstructCount := len(readWorkerEvents())
	_, _, err = f.runTool(t, InstructWorkerTool, "outbox-inst-2", instArgs, false)
	testutil.FailErr(t, "replay instruct_worker", err)
	if got := len(readWorkerEvents()); got != afterInstructCount {
		t.Fatalf("worker outbox events after instruct replay = %d, want %d", got, afterInstructCount)
	}

	// 4. Settling round 2 notifies both pending and paused dependents with ready
	// state, deduplicated even when two prerequisite edges target the same worker.
	assertRound2SettleNotifiesDependents(t, f, prodJobID, round2JobID, depJobID, pausedJobID, readWorkerEvents, countEvent)

	// 5. Direct job without a worker record still notifies its dependent on settle.
	assertDirectJobSettleNotifiesDependent(t, f, readWorkerEvents, countEvent)

	// 6. Outbox staging failure rolls back the entire transaction for both task
	// and instruct_worker (no worker, job, round, or outbox row left behind).
	assertOutboxFailureRollsBackStarts(t, f, outbox, readWorkerEvents)
}

func assertRound2SettleNotifiesDependents(
	t *testing.T,
	f *roundsRoundsFixture,
	prodJobID, round2JobID, depJobID, pausedJobID string,
	readWorkerEvents func() []api.WorkerEvent,
	countEvent func([]api.WorkerEvent, string) []api.WorkerEvent,
) {
	t.Helper()
	ctx := t.Context()
	_, err := f.db.ExecContext(ctx, `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES (?, ?)`, depJobID, round2JobID)
	testutil.FailErr(t, "insert second edge to same worker", err)
	claimedR2, err := f.queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "runner-1"})
	testutil.FailErr(t, "claim producer round 2", err)
	if claimedR2 == nil || claimedR2.ID != round2JobID {
		t.Fatalf("claimed = %+v, want round 2 job %s", claimedR2, round2JobID)
	}
	beforeSettleCount := len(readWorkerEvents())
	ok, err := f.queue.Complete(ctx, claimedR2, api.WorkerResult{
		Status:           "complete",
		Summary:          "round 2 complete",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete producer round 2", err)
	if !ok {
		t.Fatal("complete producer round 2 = false, want true")
	}
	settleEvents := readWorkerEvents()[beforeSettleCount:]
	depSettledEvs := countEvent(settleEvents, depJobID)
	hasDepState := func(deps []api.WorkerDependency, id string, want api.WorkerDependencyState) bool {
		for _, dep := range deps {
			if dep.WorkerID == id && dep.State == want {
				return true
			}
		}
		return false
	}
	if len(depSettledEvs) != 1 || !hasDepState(depSettledEvs[0].Dependencies, prodJobID, api.WorkerDependencyStateReady) {
		t.Fatalf("pending dependent outbox events on round 2 settle = %+v, want 1 deduplicated event with dependency %s ready", depSettledEvs, prodJobID)
	}
	pausedSettledEvs := countEvent(settleEvents, pausedJobID)
	if len(pausedSettledEvs) != 1 || len(pausedSettledEvs[0].Dependencies) != 1 || pausedSettledEvs[0].Dependencies[0].WorkerID != prodJobID || pausedSettledEvs[0].Dependencies[0].State != api.WorkerDependencyStateReady {
		t.Fatalf("paused dependent outbox events on round 2 settle = %+v, want 1 event with dependency %s ready", pausedSettledEvs, prodJobID)
	}
}

func assertDirectJobSettleNotifiesDependent(
	t *testing.T,
	f *roundsRoundsFixture,
	readWorkerEvents func() []api.WorkerEvent,
	countEvent func([]api.WorkerEvent, string) []api.WorkerEvent,
) {
	t.Helper()
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := f.db.ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, status, prompt, brief, scope_json, created_at)
		VALUES ('direct-prod', ?, 'rounds-coord', 'repo-researcher', 'pending', 'direct work', 'direct work', '{"mode":"read"}', ?),
		       ('direct-dep', ?, 'rounds-coord', 'repo-researcher', 'pending', 'after direct', 'after direct', '{"mode":"read"}', ?)`,
		testdbseed.DefaultProjectID, now, testdbseed.DefaultProjectID, now)
	testutil.FailErr(t, "insert direct jobs without worker", err)
	_, err = f.db.ExecContext(ctx, `INSERT INTO worker_prerequisites (worker_job_id, prerequisite_id) VALUES ('direct-dep', 'direct-prod')`)
	testutil.FailErr(t, "insert direct prerequisite", err)
	// Claim pending consumer first if needed, then claim direct-prod.
	var claimedDirect *api.WorkerTask
	for range 4 {
		c, claimErr := f.queue.ClaimNext(ctx, ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "runner-1"})
		testutil.FailErr(t, "claim direct producer", claimErr)
		if c == nil {
			break
		}
		if c.ID == "direct-prod" {
			claimedDirect = c
			break
		}
	}
	if claimedDirect == nil {
		t.Fatal("failed to claim direct-prod job")
	}
	beforeDirectSettle := len(readWorkerEvents())
	ok, err := f.queue.Complete(ctx, claimedDirect, api.WorkerResult{
		Status:           "complete",
		Summary:          "direct complete",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete direct producer", err)
	if !ok {
		t.Fatal("complete direct producer = false, want true")
	}
	directDepEvs := countEvent(readWorkerEvents()[beforeDirectSettle:], "direct-dep")
	if len(directDepEvs) != 1 || len(directDepEvs[0].Dependencies) != 1 || directDepEvs[0].Dependencies[0].WorkerID != "direct-prod" || directDepEvs[0].Dependencies[0].State != api.WorkerDependencyStateReady {
		t.Fatalf("direct dependent outbox events on settle = %+v, want 1 event with dependency direct-prod ready", directDepEvs)
	}
}

func assertOutboxFailureRollsBackStarts(
	t *testing.T,
	f *roundsRoundsFixture,
	outbox *failingOutbox,
	readWorkerEvents func() []api.WorkerEvent,
) {
	t.Helper()
	ctx := t.Context()
	var workersBefore, jobsBefore, roundsBefore int
	testutil.FailErr(t, "count workers before", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers`).Scan(&workersBefore))
	testutil.FailErr(t, "count jobs before", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobsBefore))
	testutil.FailErr(t, "count rounds before", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_rounds`).Scan(&roundsBefore))
	outboxBefore := len(readWorkerEvents())

	outbox.failNext.Store(true)
	_, _, err := f.runTool(t, "task", "outbox-fail-task", map[string]any{
		"agent_type": "repo-researcher",
		"name":       "rolled-back",
		"brief":      map[string]any{"goal": "should roll back", "done_when": []any{"Return grounded results."}},
		"scope":      map[string]any{"mode": "read"},
	}, false)
	outbox.failNext.Store(false)
	if err == nil || !strings.Contains(err.Error(), "simulated outbox staging failure") {
		t.Fatalf("task err = %v, want simulated outbox staging failure", err)
	}

	outbox.failNext.Store(true)
	_, _, err = f.runTool(t, InstructWorkerTool, "outbox-fail-inst", map[string]any{
		"worker":       "producer",
		"instructions": "should roll back round 3",
	}, false)
	outbox.failNext.Store(false)
	if err == nil || !strings.Contains(err.Error(), "simulated outbox staging failure") {
		t.Fatalf("instruct_worker err = %v, want simulated outbox staging failure", err)
	}

	var workersAfter, jobsAfter, roundsAfter int
	testutil.FailErr(t, "count workers after", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM workers`).Scan(&workersAfter))
	testutil.FailErr(t, "count jobs after", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_jobs`).Scan(&jobsAfter))
	testutil.FailErr(t, "count rounds after", f.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM worker_rounds`).Scan(&roundsAfter))
	outboxAfter := len(readWorkerEvents())
	if workersAfter != workersBefore || jobsAfter != jobsBefore || roundsAfter != roundsBefore || outboxAfter != outboxBefore {
		t.Fatalf("outbox failure did not roll back start: workers %d->%d jobs %d->%d rounds %d->%d outbox %d->%d",
			workersBefore, workersAfter, jobsBefore, jobsAfter, roundsBefore, roundsAfter, outboxBefore, outboxAfter)
	}
}

func TestWorkerJobFileListIntegrity(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "files.db")
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	q := NewSQLServices(database, 4).Queue
	task := api.WorkerTask{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "first", Brief: "First", Files: []string{"file", " "},
	}
	var invalid *workerrecords.TextListError
	if _, err := q.Enqueue(ctx, task); !errors.As(err, &invalid) || invalid.Index != 1 {
		t.Errorf("enqueue invalid files: %v", err)
	}
	task.Files = []string{" good "}
	id, err := q.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue good files", err)
	if row, ok, err := q.reads.ReadTask(ctx, id); err != nil || !ok || !slices.Equal(row.Files, []string{"good"}) {
		t.Errorf("files after admission %+v %v", row, err)
	}
	store := func(raw any) {
		t.Helper()
		_, err := database.ExecContext(ctx, "UPDATE worker_jobs SET files_json=? WHERE id=?", raw, id)
		testutil.FailErr(t, "set files", err)
	}
	for _, raw := range []any{nil, "", "null", "[]"} {
		store(raw)
		if row, ok, err := q.reads.ReadTask(ctx, id); err != nil || !ok || len(row.Files) != 0 {
			t.Fatalf("read absent %v: %+v %v", raw, row, err)
		}
	}
	claim := ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}
	for _, raw := range []string{`["first",null]`, `["first"," "]`, `["first",7]`} {
		store(raw)
		if _, err := q.Branches.ClaimWorkerBranch(ctx, id); !errors.Is(err, db.ErrDamaged) {
			t.Fatalf("branch claim for %s: %v", raw, err)
		}
		if _, err := q.ClaimNext(ctx, claim); !errors.Is(err, jobstate.ErrUnreadableAssignment) {
			t.Fatalf("queue claim for %s: %v", raw, err)
		}
	}
	store(`["fixed"]`)
	row, err := q.ClaimNext(ctx, claim)
	testutil.FailErr(t, "claim repaired worker", err)
	if !slices.Equal(row.Files, []string{"fixed"}) || row.Attempt != 1 {
		t.Fatalf("repaired task %+v", row)
	}
}
