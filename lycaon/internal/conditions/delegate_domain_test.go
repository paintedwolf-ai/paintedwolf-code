package conditions

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func delegateTestRegistry(t *testing.T, deps RegistryDeps) *ConditionRegistry {
	t.Helper()
	reg, err := NewDefaultRegistry(deps)
	testutil.FailErr(t, "NewDefaultRegistry", err)
	return reg
}

func TestReconOrBoardReadyFromVars(t *testing.T) {
	reg := delegateTestRegistry(t, RegistryDeps{})
	ok, err := reg.Evaluate("recon_or_board_ready", EvalContext{
		Vars: map[string]any{"board": map[string]any{"orient_ready": true}},
	})
	testutil.FailErr(t, "Evaluate recon_or_board_ready", err)
	if !ok {
		t.Fatal("expected orient_ready true")
	}
	ok, err = reg.Evaluate("recon_or_board_ready", EvalContext{Vars: map[string]any{}})
	testutil.FailErr(t, "Evaluate recon_or_board_ready empty", err)
	if ok {
		t.Fatal("expected false without board vars")
	}
}

func TestWorkerCycleReadyRequiresEvalHookAndProof(t *testing.T) {
	reg := delegateTestRegistry(t, RegistryDeps{
		WorkerCycleIdle: func(_, _, _ string) (bool, error) { return true, nil },
	})
	vars := map[string]any{
		"worker_cycle": map[string]any{
			"evaluating":        true,
			"summary_status":    "complete",
			"completing_job_id": "job-1",
		},
	}
	ok, err := reg.Evaluate("worker_cycle_ready", EvalContext{Vars: vars})
	testutil.FailErr(t, "Evaluate worker_cycle_ready", err)
	if !ok {
		t.Fatal("expected worker cycle ready")
	}
	applicable, err := reg.Applicable("worker_cycle_ready", EvalContext{Vars: vars})
	testutil.FailErr(t, "Applicable worker_cycle_ready", err)
	if !applicable {
		t.Fatal("worker cycle gate must be applicable during terminal proof evaluation")
	}
	ok, err = reg.Evaluate("worker_cycle_ready", EvalContext{Vars: map[string]any{
		"worker_cycle": map[string]any{"evaluating": true, "summary_status": "partial"},
	}})
	testutil.FailErr(t, "Evaluate worker_cycle_ready partial", err)
	if ok {
		t.Fatal("partial summary must not satisfy worker_cycle_ready")
	}
	ok, err = reg.Evaluate("worker_cycle_ready", EvalContext{Vars: map[string]any{
		"worker_cycle": map[string]any{
			"evaluating":        true,
			"summary_status":    "open",
			"completing_job_id": "job-1",
		},
	}})
	testutil.FailErr(t, "Evaluate worker_cycle_ready open", err)
	if !ok {
		t.Fatal("open summary should satisfy worker_cycle_ready")
	}
	ok, err = reg.Evaluate("worker_cycle_ready", EvalContext{Vars: map[string]any{}})
	testutil.FailErr(t, "Evaluate worker_cycle_ready no hook", err)
	if ok {
		t.Fatal("user message path must not satisfy worker_cycle_ready without evaluating hook")
	}
	applicable, err = reg.Applicable("worker_cycle_ready", EvalContext{Vars: map[string]any{}})
	testutil.FailErr(t, "Applicable worker_cycle_ready no hook", err)
	if applicable {
		t.Fatal("worker cycle gate must be dormant outside terminal proof evaluation")
	}
	applicable, err = reg.Applicable("recon_or_board_ready", EvalContext{Vars: map[string]any{}})
	testutil.FailErr(t, "Applicable recon_or_board_ready", err)
	if !applicable {
		t.Fatal("ordinary gates must remain applicable")
	}
}

func TestWorkerCycleReadyRequiresIdleCycle(t *testing.T) {
	reg := delegateTestRegistry(t, RegistryDeps{
		WorkerCycleIdle: func(_, _, excluding string) (bool, error) {
			return excluding == "job-1", nil
		},
	})
	vars := map[string]any{
		"worker_cycle": map[string]any{
			"evaluating":        true,
			"summary_status":    "complete",
			"completing_job_id": "job-1",
		},
	}
	ok, err := reg.Evaluate("worker_cycle_ready", EvalContext{Vars: vars})
	testutil.FailErr(t, "Evaluate worker_cycle_ready", err)
	if !ok {
		t.Fatal("expected idle cycle")
	}
	regBusy := delegateTestRegistry(t, RegistryDeps{
		WorkerCycleIdle: func(_, _, _ string) (bool, error) { return false, nil },
	})
	ok, err = regBusy.Evaluate("worker_cycle_ready", EvalContext{Vars: vars})
	testutil.FailErr(t, "Evaluate worker_cycle_ready busy", err)
	if ok {
		t.Fatal("in-flight jobs must block worker_cycle_ready")
	}
}

func TestChildRunCompleteAndFailed(t *testing.T) {
	lookupErr := errors.New("child run store unavailable")
	reg := delegateTestRegistry(t, RegistryDeps{
		ChildRunStatus: func(_ context.Context, childRunID string) (string, error) {
			switch childRunID {
			case "child-ok":
				return string(api.WorkflowRunStatusComplete), nil
			case "child-bad":
				return "failed", nil
			case "child-err":
				return "", lookupErr
			default:
				return "", nil
			}
		},
	})
	// Without child_run.id or child_run.status, gate stays closed even if WorkflowRunID is set.
	ok, err := reg.Evaluate("child_run_complete", EvalContext{WorkflowRunID: "parent-run"})
	testutil.FailErr(t, "Evaluate child_run_complete without child_run.id", err)
	if ok {
		t.Fatal("expected child_run_complete false when no child_run.id is stored")
	}
	// Genuine absence (unknown child ID with nil error) evaluates false without error.
	ok, err = reg.Evaluate("child_run_complete", EvalContext{
		WorkflowRunID: "parent-run",
		Vars:          map[string]any{"child_run": map[string]any{"id": "child-missing"}},
	})
	testutil.FailErr(t, "Evaluate child_run_complete missing", err)
	if ok {
		t.Fatal("expected child_run_complete false for absent child run")
	}
	ok, err = reg.Evaluate("child_run_complete", EvalContext{
		WorkflowRunID: "parent-run",
		Vars:          map[string]any{"child_run": map[string]any{"id": "child-ok"}},
	})
	testutil.FailErr(t, "Evaluate child_run_complete", err)
	if !ok {
		t.Fatal("expected child complete")
	}
	ok, err = reg.Evaluate("child_run_failed", EvalContext{
		WorkflowRunID: "parent-run",
		Vars:          map[string]any{"child_run": map[string]any{"id": "child-bad"}},
	})
	testutil.FailErr(t, "Evaluate child_run_failed", err)
	if !ok {
		t.Fatal("expected child failed")
	}
	// A stamped status without child_run.id (e.g. saved by 1.0.2) still reads as-is.
	ok, err = reg.Evaluate("child_run_complete", EvalContext{
		Vars: map[string]any{"child_run": map[string]any{"status": "complete"}},
	})
	testutil.FailErr(t, "Evaluate child_run_complete vars", err)
	if !ok {
		t.Fatal("expected vars child complete")
	}
	// Lookup errors propagate and stay unknown through negation rather than flipping true.
	errCtx := EvalContext{
		WorkflowRunID: "parent-run",
		Vars:          map[string]any{"child_run": map[string]any{"id": "child-err"}},
	}
	if _, err := reg.Evaluate("child_run_complete", errCtx); !errors.Is(err, lookupErr) {
		t.Fatalf("child_run_complete lookup error = %v, want %v", err, lookupErr)
	}
	evaluateExpression := func(expr string, ctx EvalContext) (bool, error) {
		node, err := reg.ParseExpression(expr)
		testutil.FailErr(t, "parse "+expr, err)
		return reg.EvaluateExpression(node, ctx)
	}
	if _, err := evaluateExpression("not child_run_complete", errCtx); !errors.Is(err, lookupErr) {
		t.Fatalf("not child_run_complete lookup error = %v, want %v", err, lookupErr)
	}
	// A decisive true OR alternative still resolves true when the failing lookup is paired with it.
	orCtx := EvalContext{
		WorkflowRunID: "parent-run",
		Vars: map[string]any{
			"child_run": map[string]any{"id": "child-err"},
			"board":     map[string]any{"orient_ready": true},
		},
	}
	ok, err = evaluateExpression("child_run_complete or recon_or_board_ready", orCtx)
	testutil.FailErr(t, "Evaluate decisive OR alternative", err)
	if !ok {
		t.Fatal("expected decisive true OR alternative to succeed despite child lookup error")
	}
}

func TestChildRunFailedClassifiesEveryDeclaredStatus(t *testing.T) {
	reg := delegateTestRegistry(t, RegistryDeps{})
	for _, status := range api.AllWorkflowRunStatusValues() {
		got, err := reg.Evaluate("child_run_failed", EvalContext{Vars: map[string]any{"child_run": map[string]any{"status": string(status)}}})
		if err != nil {
			t.Fatalf("%q: %v", status, err)
		}
		if want := status == api.WorkflowRunStatusFailed || status == api.WorkflowRunStatusCanceled; got != want {
			t.Errorf("%q failed=%v, want %v", status, got, want)
		}
	}
	if _, err := reg.Evaluate("child_run_failed", EvalContext{Vars: map[string]any{"child_run": map[string]any{"status": "undeclared"}}}); err == nil {
		t.Fatal("an undeclared child run status must be refused")
	}
}
