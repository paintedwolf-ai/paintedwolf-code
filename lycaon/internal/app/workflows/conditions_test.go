package workflows

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubWorkerCycleState struct {
	idle bool
	err  error
	got  string
}

func (s *stubWorkerCycleState) WorkerCycleIdleByID(_ context.Context, _, _, completingJobID string) (bool, error) {
	s.got = completingJobID
	return s.idle, s.err
}

func evalWorkerCycleReady(t *testing.T, rt *Runtime, completingJobID string) (bool, error) {
	t.Helper()
	return rt.Conditions.Evaluate("worker_cycle_ready", conditions.EvalContext{
		ProjectID: testdbseed.DefaultProjectID,
		SessionID: "session",
		Vars: map[string]any{
			"worker_cycle": map[string]any{
				"evaluating":        true,
				"summary_status":    "complete",
				"completing_job_id": completingJobID,
			},
		},
	})
}

func buildWorkerCycleConditionRuntime(t *testing.T, withQueue bool, state *stubWorkerCycleState) (*Runtime, *worker.SQLQueue, func()) {
	t.Helper()
	database := testdbfixture.Open(t, "workflow-cond.db")
	testdbseed.InsertSessionWithRoot(t, database, "session", testdbseed.DefaultProjectID, t.TempDir())
	var queue *worker.SQLQueue
	if withQueue {
		queue = worker.NewSQLServices(database, 1).Queue
	}
	deps := Dependencies{
		Database:      database,
		DataDir:       t.TempDir(),
		Sessions:      store.NewSQL(database),
		AuthzRecorder: authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}},
		WorkerQueue:   queue,
	}
	if state != nil {
		deps.WorkerState = state
	}
	rt, err := Build(t.Context(), deps, nil)
	testutil.FailErr(t, "build workflow runtime", err)
	return rt, queue, func() { _ = database.Close() }
}

func TestWorkerCycleReadyConditionEvaluation(t *testing.T) {
	t.Parallel()

	t.Run("delegates to WorkerState when configured", func(t *testing.T) {
		t.Parallel()
		stub := &stubWorkerCycleState{idle: false}
		rt, _, _ := buildWorkerCycleConditionRuntime(t, false, stub)
		ok, err := evalWorkerCycleReady(t, rt, "job-excl")
		testutil.FailErr(t, "evaluate WorkerState", err)
		if ok || stub.got != "job-excl" {
			t.Fatalf("ok=%t got=%q, want false and job-excl", ok, stub.got)
		}
	})

	t.Run("nil queue disabled path succeeds without typed-nil dereference", func(t *testing.T) {
		t.Parallel()
		rt, _, _ := buildWorkerCycleConditionRuntime(t, false, nil)
		ok, err := evalWorkerCycleReady(t, rt, "")
		testutil.FailErr(t, "evaluate nil queue", err)
		if !ok {
			t.Fatal("expected idle=true when worker queue is nil")
		}
	})

	t.Run("parked-only worker blocks idle", func(t *testing.T) {
		t.Parallel()
		rt, queue, _ := buildWorkerCycleConditionRuntime(t, true, nil)
		_, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: "session", ProjectID: testdbseed.DefaultProjectID,
			WorkerName: "w-parked", AgentType: "path-explorer", Prompt: "p", Brief: "b",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue parked", err)
		claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{
			ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "t", ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "claim parked", err)
		won, err := queue.Park(t.Context(), claimed)
		testutil.FailErr(t, "park worker", err)
		if !won {
			t.Fatal("expected park to win")
		}
		ok, err := evalWorkerCycleReady(t, rt, "")
		testutil.FailErr(t, "evaluate parked", err)
		if ok {
			t.Fatal("parked-only worker must not satisfy worker_cycle_ready")
		}
	})

	t.Run("completing exclusion satisfies alone and blocks with live sibling", func(t *testing.T) {
		t.Parallel()
		rt, queue, _ := buildWorkerCycleConditionRuntime(t, true, nil)
		job1, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: "session", ProjectID: testdbseed.DefaultProjectID,
			WorkerName: "w1", AgentType: "path-explorer", Prompt: "p1", Brief: "b1",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue w1", err)
		ok, err := evalWorkerCycleReady(t, rt, job1)
		testutil.FailErr(t, "evaluate solo completing exclusion", err)
		if !ok {
			t.Fatal("expected solo completing job exclusion to satisfy worker_cycle_ready")
		}
		_, err = queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
			ParentSessionID: "session", ProjectID: testdbseed.DefaultProjectID,
			WorkerName: "w2", AgentType: "path-explorer", Prompt: "p2", Brief: "b2",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		testutil.FailErr(t, "enqueue w2", err)
		ok, err = evalWorkerCycleReady(t, rt, job1)
		testutil.FailErr(t, "evaluate completing exclusion with sibling", err)
		if ok {
			t.Fatal("expected live sibling to block worker_cycle_ready even with completing exclusion")
		}
	})

	t.Run("failed storage read propagates error rather than satisfying idle", func(t *testing.T) {
		t.Parallel()
		rt, _, closeDB := buildWorkerCycleConditionRuntime(t, true, nil)
		closeDB()
		ok, err := evalWorkerCycleReady(t, rt, "")
		if err == nil || ok {
			t.Fatalf("closed db returned ok=%t err=%v, want false and non-nil error", ok, err)
		}
	})
}
