package workflows

import (
	"testing"

	"github.com/lycaon/lycaon/internal/authzcontext"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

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

func buildWorkerCycleConditionRuntime(
	t *testing.T,
	withQueue bool,
	withWorkerState bool,
) (*Runtime, *worker.SQLQueue, func()) {
	t.Helper()
	database := testdbfixture.Open(t, "workflow-cond.db")
	testdbseed.InsertSessionWithRoot(t, database, "session", testdbseed.DefaultProjectID, t.TempDir())
	var workers worker.SQLServices
	if withQueue {
		workers = worker.NewSQLServices(database, 1)
	}
	recorder := authzcontext.LedgerRecorder{Ledger: &authzcontext.Ledger{Store: authzcontext.NewSQLStore(database)}}
	deps := Dependencies{
		Database:      database,
		DataDir:       t.TempDir(),
		Sessions:      store.NewSQL(database),
		AuthzRecorder: recorder,
	}
	rt, err := Build(t.Context(), deps, nil)
	testutil.FailErr(t, "build workflow runtime", err)
	postures, err := profiles.LoadPostureRegistry()
	testutil.FailErr(t, "load posture registry", err)
	condDeps := ConditionDependencies{
		Checkpoints:      hitl.NewCheckpoints(hitl.NewSQLStore(database), nil, recorder),
		Postures:         postures,
		EffectiveCatalog: extpacks.Resolve(t.Context(), extpacks.ResolveInput{}),
		WorkerTasks:      workers.Tasks,
	}
	if withWorkerState && withQueue {
		st := &workeroutcomes.State{}
		st.SetWorkers(workers.Tasks)
		st.SetBoundedLedger(workers.Tasks.ParentReads)
		condDeps.WorkerState = st
	}
	testutil.FailErr(t, "build conditions", rt.BuildConditions(t.Context(), condDeps))
	return rt, workers.Queue, func() { _ = database.Close() }
}

func enqueueAndCompletePendingDelivery(t *testing.T, queue *worker.SQLQueue, name string) string {
	t.Helper()
	jobID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		WorkerName: name, AgentType: "path-explorer", Prompt: "p", Brief: "b",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue "+name, err)
	claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "t", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim "+name, err)
	won, err := queue.Complete(t.Context(), claimed, api.WorkerResult{
		Status:  "complete",
		Summary: "done",
		CompletionReport: &api.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "done",
		},
	})
	testutil.FailErr(t, "complete "+name, err)
	if !won {
		t.Fatalf("expected completion of %s to win", name)
	}
	return jobID
}

func TestWorkerCycleReadyConditionEvaluation(t *testing.T) {
	t.Parallel()

	for _, withState := range []bool{true, false} {
		mode := "queue_fallback"
		if withState {
			mode = "worker_state"
		}
		t.Run(mode+"_terminal_publisher_exclusion", func(t *testing.T) {
			t.Parallel()
			rt, queue, _ := buildWorkerCycleConditionRuntime(t, true, withState)
			job1 := enqueueAndCompletePendingDelivery(t, queue, "w1")
			if ok, err := evalWorkerCycleReady(t, rt, ""); err != nil || ok {
				t.Fatalf("without exclusion: ok=%t err=%v, want false nil", ok, err)
			}
			if ok, err := evalWorkerCycleReady(t, rt, "wrong-job"); err != nil || ok {
				t.Fatalf("with wrong exclusion: ok=%t err=%v, want false nil", ok, err)
			}
			if ok, err := evalWorkerCycleReady(t, rt, job1); err != nil || !ok {
				t.Fatalf("exact terminal publisher alone: ok=%t err=%v, want true nil", ok, err)
			}
			_, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "session", ProjectID: testdbseed.DefaultProjectID,
				WorkerName: "w2", AgentType: "path-explorer", Prompt: "p2", Brief: "b2",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue sibling w2", err)
			if ok, err := evalWorkerCycleReady(t, rt, job1); err != nil || ok {
				t.Fatalf("with active sibling: ok=%t err=%v, want false nil", ok, err)
			}
		})
	}

	for _, withState := range []bool{true, false} {
		mode := "queue_fallback"
		if withState {
			mode = "worker_state"
		}
		t.Run(mode+"_parked_worker_holds_until_the_set_settles", func(t *testing.T) {
			t.Parallel()
			rt, queue, _ := buildWorkerCycleConditionRuntime(t, true, withState)
			settled := enqueueAndCompletePendingDelivery(t, queue, "w-settled")
			parkedID, err := queue.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "session", ProjectID: testdbseed.DefaultProjectID,
				WorkerName: "w-parked", AgentType: "path-explorer", Prompt: "p", Brief: "b",
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue parked", err)
			claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{
				ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "t", ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "claim parked", err)
			if won, err := queue.Park(t.Context(), claimed); err != nil || !won {
				t.Fatalf("park: won=%t err=%v", won, err)
			}
			if ok, err := evalWorkerCycleReady(t, rt, settled); err != nil || ok {
				t.Fatalf("settled publisher with parked sibling: ok=%t err=%v, want false nil", ok, err)
			}
			testutil.FailErr(t, "deliver settled outcome", queue.MarkOutcomeDelivered(t.Context(), settled))
			if ok, err := evalWorkerCycleReady(t, rt, ""); err != nil || ok {
				t.Fatalf("delivered sibling with parked worker: ok=%t err=%v, want false nil", ok, err)
			}
			testutil.FailErr(t, "cancel parked", queue.Cancel(t.Context(), parkedID, nil))
			if ok, err := evalWorkerCycleReady(t, rt, parkedID); err != nil || !ok {
				t.Fatalf("last worker settled as publisher: ok=%t err=%v, want true nil", ok, err)
			}
		})
	}

	t.Run("nil queue disabled path succeeds without typed-nil dereference", func(t *testing.T) {
		t.Parallel()
		rt, _, _ := buildWorkerCycleConditionRuntime(t, false, false)
		ok, err := evalWorkerCycleReady(t, rt, "")
		testutil.FailErr(t, "evaluate nil queue", err)
		if !ok {
			t.Fatal("expected idle=true when worker queue is nil")
		}
	})

	t.Run("parked-only worker blocks idle", func(t *testing.T) {
		t.Parallel()
		rt, queue, _ := buildWorkerCycleConditionRuntime(t, true, false)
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

	t.Run("failed storage read propagates error rather than satisfying idle", func(t *testing.T) {
		t.Parallel()
		rt, _, closeDB := buildWorkerCycleConditionRuntime(t, true, false)
		closeDB()
		ok, err := evalWorkerCycleReady(t, rt, "")
		if err == nil || ok {
			t.Fatalf("closed db returned ok=%t err=%v, want false and non-nil error", ok, err)
		}
	})
}

func TestChildRunStatusReadErrorPropagates(t *testing.T) {
	t.Parallel()
	evalChildComplete := func(rt *Runtime, childID string) (bool, error) {
		return rt.Conditions.Evaluate("child_run_complete", conditions.EvalContext{
			ProjectID: testdbseed.DefaultProjectID,
			SessionID: "session",
			Vars: map[string]any{
				"child_run": map[string]any{"id": childID},
			},
		})
	}

	rt, _, closeDB := buildWorkerCycleConditionRuntime(t, false, false)
	// Not found is a valid "not complete" answer with no error.
	ok, err := evalChildComplete(rt, "missing-child-run")
	testutil.FailErr(t, "not found child run", err)
	if ok {
		t.Fatal("missing child run must not satisfy child_run_complete")
	}

	// A real storage read error must propagate rather than turning into "no status".
	closeDB()
	ok, err = evalChildComplete(rt, "unreadable-child-run")
	if err == nil || ok {
		t.Fatalf("closed db child_run_complete returned ok=%t err=%v, want false and non-nil error", ok, err)
	}
}
