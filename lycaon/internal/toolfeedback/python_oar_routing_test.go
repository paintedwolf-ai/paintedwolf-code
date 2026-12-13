package toolfeedback

import (
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func requireRefusal(t *testing.T, err error, wantCode string) (*guidance.Refusal, []toolreach.Call) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s refusal, got nil", wantCode)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok {
		t.Fatalf("expected guidance.Refusal, got %T: %v", err, err)
	}
	if refusal.Code() != wantCode {
		t.Fatalf("refusal code = %q, want %q", refusal.Code(), wantCode)
	}
	fb := refusal.Facts.FeedbackFor(wantCode)
	// Never serialize a duplicate routing description in details.
	if _, dup := fb.Details["python_oar_recovery"]; dup {
		t.Fatalf("refusal details must not serialize duplicate python_oar_recovery object")
	}
	calls, _ := fb.Details[api.ToolFeedbackNextCalls].([]toolreach.Call)
	return refusal, calls
}

func TestBundledPythonRequiresGuestEvidence(t *testing.T) {
	for _, tool := range []string{"command", "verify"} {
		gc := oar.NewGuardContext()
		gc.ObserveToolCall(tool, map[string]any{"command": "python3 -c 'raise ValueError(1)'"})
		if needsPythonOARRecovery(gc, &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED"}) {
			t.Fatalf("%s selected guest recovery without guest facts", tool)
		}
		for _, data := range []map[string]any{{"python_guest": true}, {"python_bundled_unavailable": true}, {"runtime_kind": pythonevidence.RuntimeKindPortablePython}} {
			if !needsPythonOARRecovery(gc, &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED", Data: data}) {
				t.Fatalf("%s lost guest recovery for %+v", tool, data)
			}
		}
	}
}

// Trigger 3: A declared project runner reports a failing test or missing project dependency.
func TestOARTrigger3DeclaredProjectRunnerNoPortablePythonRouting(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "request_tools"}))

	// Pre-invoke of declared project runner is not blocked by PYTHON_TOOL_REQUIRED.
	if err := bp.Evaluate(ctx, oar.AnchorToolPreInvoke, "command", "implement", map[string]any{"command": "external -- python3 -m pytest"}, nil); err != nil {
		t.Fatalf("declared project runner must not be blocked: %v", err)
	}
	gc := oar.NewGuardContext()
	gc.ObserveToolCall("command", map[string]any{"command": "external -- python3 -m pytest"})
	tr := &toolrejection.ToolReject{Code: "PROJECT_RUNNER_FAILURE", Data: map[string]any{"exit_code": 1, "diagnostic": "ModuleNotFoundError: project_dep"}}
	ApplyToolRejectObservations(gc, tr)
	if needsPythonOARRecovery(gc, tr) || gc.ObservedRejectCode != tr.Code {
		t.Fatalf("project runner misclassified as guest: %+v", gc.ObservationData)
	}
}

// Trigger 4: A command pipeline fails in a shell stage (even if a portable Python stage ran earlier).
func TestOARTrigger4CommandPipelineShellStagePreservesCommandInitiator(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "sess-1", Posture: "ask"})
	ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command", "read"}))

	args := map[string]any{"command": "python3 gen.py && rm out.txt"}
	tr := &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED", Data: map[string]any{"source_line": 2, "source_column": 1, "prior_completed_effects": 1, "stopped_operation": "rm"}}
	gc := oar.NewGuardContext()
	gc.ObserveToolCall("command", args)
	ApplyToolRejectObservations(gc, tr)
	if needsPythonOARRecovery(gc, tr) || gc.ObservationData["command"] != "rm" || gc.ObservationData["source_line"] != 2 || gc.ObservationData["source_column"] != 1 || gc.ObservationData["prior_completed_effects"] != 1 {
		t.Fatalf("lost stopped shell stage: %+v", gc.ObservationData)
	}
	_, calls := requireRefusal(t, bp.RejectObservation(ctx, "command", "implement", args, tr), tr.Code)
	for _, call := range calls {
		if call.Tool == "python" || call.Tool == "request_tools" {
			t.Fatalf("shell stage failure routed to guest: %+v", calls)
		}
	}
}

func TestCommandRefusalPreservesPythonHeldOperation(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "read"}))
	for _, guest := range []bool{false, true} {
		for _, code := range []string{"HTTP_REQUEST_HOST_DENIED", "COMMAND_EFFECT_NOT_ALLOWED"} {
			tr := &toolrejection.ToolReject{Code: code, Data: map[string]any{
				"python_guest": guest, "python_http_request": guest && code == "HTTP_REQUEST_HOST_DENIED",
				"read_only": true, "held_operation_id": "hold-42", "rejection_reason": "denied",
			}}
			_, calls := requireRefusal(t, bp.RejectObservation(ctx, "command", "implement", nil, tr), code)
			if len(calls) != 0 {
				t.Fatalf("denied operation produced alternate calls: %+v", calls)
			}
			gc := oar.NewGuardContext()
			gc.ObserveToolCall("command", nil)
			gc.ObservationData = map[string]any{"rejection_reason": "denied"}
			publishPythonOARFacts(gc, tr)
			if got := gc.ObservationData["pending_held_operation_id"]; (got == "hold-42") != guest || gc.ObservationData["rejection_reason"] != "denied" {
				t.Fatalf("guest=%t code=%s observations=%+v", guest, code, gc.ObservationData)
			}
		}
	}
	// Scope negative control: unrelated tools (write, edit, read) are never matched by needsPythonOARRecovery.
	for _, unrelated := range []string{"write", "edit", "read", "fetch_url"} {
		gc := oar.NewGuardContext()
		gc.ObserveToolCall(unrelated, nil)
		if needsPythonOARRecovery(gc, &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED"}) {
			t.Fatalf("needsPythonOARRecovery must not match unrelated tool %q on shared code", unrelated)
		}
	}

	// Posture negative control: profile name containing "readonly" alone does NOT trigger isReadOnlyPosture.
	gcProfileNameOnly := oar.NewGuardContext()
	gcProfileNameOnly.Session.PermissionProfile = "custom_readonly_label"
	if isReadOnlyPosture(gcProfileNameOnly, &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED"}) {
		t.Fatal("isReadOnlyPosture must not infer read-only from profile name substring")
	}
}

func TestSharedEffectDenialUsesInvokedTool(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tool := range []string{"command", "read"} {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "read"}))
		tr := &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED", Data: map[string]any{"command": "python3", "prior_completed_effects": 1, "python_guest": tool == "command"}}
		gc := oar.NewGuardContext()
		gc.ObserveToolCall(tool, nil)
		ApplyToolRejectObservations(gc, tr)
		stop := recoveryStopContextFromGuard(gc, tr)
		_, calls := requireRefusal(t, bp.RejectObservation(ctx, tool, "implement", nil, tr), tr.Code)
		if len(calls) != 0 || stop.InitiatingTool != tool || stop.StoppedOperation != "python3" || stop.PriorCompletedEffects != 1 || needsPythonOARRecovery(gc, tr) != (tool == "command") {
			t.Fatalf("tool=%s stop=%+v calls=%+v", tool, stop, calls)
		}
	}
}

func TestOARRenderedBundledUnavailableUnsupportedOptionAndHeldProtections(t *testing.T) {
	bp := stockBlockPlane(t)
	extTable := toolreach.NewProgramTable(
		map[string]bool{"external": true},
		map[string]map[string]bool{"external": {"dispatch": true}},
	)
	reqExtAllowed := toolreach.Offered([]string{"command", "read"}).WithProgramTable(extTable)
	reqExtDenied := toolreach.Offered([]string{"command", "read"})

	// 1. Typed fact publication: fail-closed when availability booleans are missing,
	// and strict intersection with captured request eligibility, prior completed/uncertain effects, and held op.
	checkFacts := func(t *testing.T, tool string, reach toolreach.Request, posture string, data map[string]any, wantPath, wantExt, wantCompleted, wantUncertain bool, wantHeld string) {
		t.Helper()
		gc := oar.NewGuardContext()
		gc.ObserveToolCall(tool, nil)
		gc.Reach = reach
		gc.Session.SessionPosture = posture
		tr := &toolrejection.ToolReject{Code: "COMMAND_PLATFORM_UNAVAILABLE", BeforeEffect: true, Data: data}
		ApplyToolRejectObservations(gc, tr)
		publishPythonOARFacts(gc, tr)
		if got, _ := gc.ObservationData["python_path_alternative_available"].(bool); got != wantPath {
			t.Fatalf("python_path_alternative_available = %v, want %v (data=%+v)", got, wantPath, gc.ObservationData)
		}
		if got, _ := gc.ObservationData["python_external_alternative_available"].(bool); got != wantExt {
			t.Fatalf("python_external_alternative_available = %v, want %v (data=%+v)", got, wantExt, gc.ObservationData)
		}
		if got, _ := gc.ObservationData["python_prior_effects_completed"].(bool); got != wantCompleted {
			t.Fatalf("python_prior_effects_completed = %v, want %v (data=%+v)", got, wantCompleted, gc.ObservationData)
		}
		if got, _ := gc.ObservationData["python_prior_effects_uncertain"].(bool); got != wantUncertain {
			t.Fatalf("python_prior_effects_uncertain = %v, want %v (data=%+v)", got, wantUncertain, gc.ObservationData)
		}
		if got, _ := gc.ObservationData["pending_held_operation_id"].(string); got != wantHeld {
			t.Fatalf("pending_held_operation_id = %q, want %q", got, wantHeld)
		}
	}

	// Missing availability booleans MUST fail closed (false), even when external is on request.
	checkFacts(t, "command", reqExtAllowed, "", map[string]any{
		"command":                    "python3",
		"python_bundled_unavailable": true,
		"execution_outcome":          "not_started",
	}, false, false, false, false, "")

	// Host available + external allowed -> both true; execution_outcome alone never implies prior effects.
	checkFacts(t, "command", reqExtAllowed, "", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": true,
		"execution_outcome":                     "observed",
	}, true, true, false, false, "")

	// External denied on request -> both false despite host booleans.
	checkFacts(t, "command", reqExtDenied, "", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": true,
	}, false, false, false, false, "")

	// Read-only / Ask posture -> both false.
	checkFacts(t, "command", reqExtAllowed, "ask", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": true,
	}, false, false, false, false, "")

	// Prior completed effects WITHOUT a held operation -> completed=true, uncertain=false, held="".
	checkFacts(t, "command", reqExtAllowed, "", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": false,
		"program_completed_effects":             1,
	}, true, false, true, false, "")

	// Uncertain-only effects (no completed effects) -> completed=false, uncertain=true, alternatives suppressed.
	checkFacts(t, "command", reqExtAllowed, "", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": true,
		"program_uncertain_effects":             1,
	}, false, false, false, true, "")

	// Mixed completed + uncertain effects -> both completed=true and uncertain=true, alternatives suppressed.
	checkFacts(t, "command", reqExtAllowed, "", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": true,
		"program_completed_effects":             1,
		"program_uncertain_effects":             1,
	}, false, false, true, true, "")

	// Held operation -> suppresses both alternatives and preserves held ID.
	checkFacts(t, "verify", reqExtAllowed, "", map[string]any{
		"command":                               "python3",
		"python_bundled_unavailable":            true,
		"python_path_alternative_available":     true,
		"python_external_alternative_available": true,
		"program_completed_effects":             1,
		"held_operation_id":                     "hold-py-7",
	}, false, false, true, false, "hold-py-7")

	// 2. Render through real OAR BlockPlane for both command and verify tools.
	ctxExtAllowed := toolreach.WithRequest(t.Context(), reqExtAllowed)
	for _, tool := range []string{"command", "verify"} {
		_, calls := requireRefusal(t, bp.RejectObservation(ctxExtAllowed, tool, "implement", map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"}, &toolrejection.ToolReject{
			Code:         "COMMAND_PLATFORM_UNAVAILABLE",
			BeforeEffect: true,
			Data: map[string]any{
				"command":                               "python3",
				"python_bundled_unavailable":            true,
				"python_path_alternative_available":     true,
				"python_external_alternative_available": true,
			},
		}), "COMMAND_PLATFORM_UNAVAILABLE")
		if len(calls) != 0 {
			t.Fatalf("tool=%s unexpected next_calls: %+v", tool, calls)
		}
	}
	gc := oar.NewGuardContext()
	gc.ObserveToolCall("command", map[string]any{"command": "df ."})
	tr := &toolrejection.ToolReject{Code: "COMMAND_PLATFORM_UNAVAILABLE", Data: map[string]any{"command": "df", "capability": "filesystem statistics"}}
	ApplyToolRejectObservations(gc, tr)
	publishPythonOARFacts(gc, tr)
	if _, ok := gc.ObservationData["python_path_alternative_available"]; ok || needsPythonOARRecovery(gc, tr) {
		t.Fatalf("unrelated unavailable command acquired guest alternatives: %+v", gc.ObservationData)
	}
}
