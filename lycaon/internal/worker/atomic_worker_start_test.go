package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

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
	testutil.FailErr(t, "register task", RegisterTaskTool(reg, TaskToolDeps{
		Queue:         f.queue,
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: f.records,
		Reviews:       f.ops,
		Plan:          plan,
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
	write func(ctx context.Context, prepared api.WorkerTask, insert func(ctx context.Context, tx *sql.Tx) error) (string, error),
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
	testutil.FailErr(t, "register task", RegisterTaskTool(reg, TaskToolDeps{
		Queue:         cancelAfterEnqueueQueue{WorkerQueue: f.queue, afterEnqueue: cancel},
		Agents:        orchestrationtest.Registry(t),
		Workers:       DefaultWorkersConfig(),
		WorkerRecords: f.records,
		Reviews:       f.ops,
		Plan:          plan,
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
