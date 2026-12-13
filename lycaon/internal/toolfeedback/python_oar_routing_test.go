package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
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

// Trigger 1: A helper fails in direct Python with a normal exception (and
// ordinary direct Python calls succeed without any extra OAR routing copy).
func TestOARTrigger1DirectPythonNoExtraRoutingCopy(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"python", "command"}))

	// Normal pre-invoke of direct python produces no block or routing copy.
	if err := bp.Evaluate(ctx, oar.AnchorToolPreInvoke, "python", "implement", map[string]any{"code": "raise ValueError('bad row')"}, nil); err != nil {
		t.Fatalf("ordinary python invocation must not trigger OAR block/routing: %v", err)
	}

	// Ordinary non-policy exception from python is not rewritten into a command/external suggestion.
	err := bp.RejectObservation(ctx, "python", "implement", map[string]any{"code": "raise ValueError('bad row')"}, &toolrejection.ToolReject{
		Code: "PYTHON_RUNTIME_EXCEPTION",
		Data: map[string]any{"diagnostic": "ValueError: bad row"},
	})
	if err != nil {
		if refusal, ok := guidance.RefusalFromError(err); ok {
			if strings.Contains(refusal.Error(), "`command(") || strings.Contains(refusal.Error(), "external --") {
				t.Fatalf("direct python exception must not suggest command or external interpreter: %s", refusal.Error())
			}
		}
	}
}

// Trigger 3: A declared project runner reports a failing test or missing project dependency.
func TestOARTrigger3DeclaredProjectRunnerNoPortablePythonRouting(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"command", "python", "request_tools"}))

	// Pre-invoke of declared project runner is not blocked by PYTHON_TOOL_REQUIRED.
	if err := bp.Evaluate(ctx, oar.AnchorToolPreInvoke, "command", "implement", map[string]any{"command": "external -- python3 -m pytest"}, nil); err != nil {
		t.Fatalf("declared project runner must not be blocked: %v", err)
	}
	// Ordinary non-zero test failure is not routed to portable Python.
	if err := bp.RejectObservation(ctx, "command", "implement", map[string]any{"command": "external -- python3 -m pytest"}, &toolrejection.ToolReject{
		Code: "PROJECT_RUNNER_FAILURE",
		Data: map[string]any{"exit_code": 1, "diagnostic": "ModuleNotFoundError: project_dep"},
	}); err != nil {
		if strings.Contains(err.Error(), "`python(") || strings.Contains(err.Error(), "PYTHON_TOOL_REQUIRED") {
			t.Fatalf("project runner failure must never suggest portable python: %s", err.Error())
		}
	}
}

// Trigger 4: A command pipeline fails in a shell stage (even if a portable Python stage ran earlier).
func TestOARTrigger4CommandPipelineShellStagePreservesCommandInitiator(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "sess-1", Posture: "ask"})
	ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command", "python", "read"}))

	err := bp.RejectObservation(ctx, "command", "implement", map[string]any{"command": "python3 gen.py && rm out.txt"}, &toolrejection.ToolReject{
		Code: "COMMAND_EFFECT_NOT_ALLOWED",
		Data: map[string]any{
			"source_line":             2,
			"source_column":           1,
			"prior_completed_effects": 1,
		},
	})
	refusal, calls := requireRefusal(t, err, "COMMAND_EFFECT_NOT_ALLOWED")
	if !strings.Contains(refusal.Copy["what"], "at 2:1") {
		t.Fatalf("rendered what did not identify stopped shell stage 2:1: %q", refusal.Copy["what"])
	}
	if strings.Contains(refusal.Copy["fix"], "read_only") {
		t.Fatalf("command received a direct Python recovery form: %q", refusal.Copy["fix"])
	}
	for _, call := range calls {
		if call.Tool == "python" || call.Tool == "request_tools" {
			t.Fatalf("shell stage failure must not route to python: %+v", calls)
		}
	}
	if strings.Contains(refusal.Copy["fix"], "`python(") {
		t.Fatalf("shell stage failure copy must not suggest python: %q", refusal.Copy["fix"])
	}
}

// Trigger 5: Either tool (python or command) reaches the same denied HTTP request or workspace write.
func TestOARTrigger5DeniedHTTPOrWriteForbidsLanguageSwitchAndSurfacesHeldOp(t *testing.T) {
	bp := stockBlockPlane(t)
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"python", "command", "read"}))

	for _, toolName := range []string{"python", "command"} {
		t.Run(toolName+"_http_denied_with_held_op", func(t *testing.T) {
			err := bp.RejectObservation(ctx, toolName, "implement", nil, &toolrejection.ToolReject{
				Code: "HTTP_REQUEST_HOST_DENIED",
				Data: map[string]any{
					"rejection_reason":        "egress destination not approved.",
					"http_requests_started":   1,
					"http_responses_received": 0,
					"held_operation_id":       "hold-http-42",
				},
			})
			refusal, calls := requireRefusal(t, err, "HTTP_REQUEST_HOST_DENIED")
			if len(calls) != 0 {
				t.Fatalf("HTTP denial must not offer tool-switch next_calls: %+v", calls)
			}
			// Typed pending_held_operation_id observation is published without
			// formatting an English sentence into rejection_reason.
			gcCheck := oar.NewGuardContext()
			gcCheck.ObserveToolCall(toolName, nil)
			gcCheck.ObservationData = map[string]any{"rejection_reason": "egress destination not approved."}
			publishPythonOARFacts(gcCheck, &toolrejection.ToolReject{
				Code: "HTTP_REQUEST_HOST_DENIED",
				Data: map[string]any{"held_operation_id": "hold-http-42"},
			})
			if got := gcCheck.ObservationData["pending_held_operation_id"]; (got == "hold-http-42") != (toolName == "python") {
				t.Fatalf("pending_held_operation_id = %v, want %q", got, "hold-http-42")
			}
			if got := gcCheck.ObservationData["rejection_reason"]; got != "egress destination not approved." {
				t.Fatalf("rejection_reason was mutated with formatted prose: %q", got)
			}
			if strings.Contains(refusal.Copy["fix"], "`python(") || strings.Contains(refusal.Copy["fix"], "`command(") {
				t.Fatalf("HTTP denial must not suggest switching languages: %q", refusal.Copy["fix"])
			}
		})

		t.Run(toolName+"_workspace_write_denied", func(t *testing.T) {
			err := bp.RejectObservation(ctx, toolName, "implement", nil, &toolrejection.ToolReject{
				Code: "COMMAND_EFFECT_NOT_ALLOWED",
				Data: map[string]any{
					"read_only":     true,
					"source_line":   4,
					"source_column": 2,
				},
			})
			refusal, calls := requireRefusal(t, err, "COMMAND_EFFECT_NOT_ALLOWED")
			if len(calls) != 0 {
				t.Fatalf("workspace write denial must not offer tool-switch next_calls: %+v", calls)
			}
			if strings.Contains(refusal.Copy["fix"], "read_only") != (toolName == "python") {
				t.Fatalf("rendered fix missing read_only form: %q", refusal.Copy["fix"])
			}
		})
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
	for _, tool := range []string{"python", "command", "read"} {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"python", "command", "read"}))
		r, calls := requireRefusal(t, bp.RejectObservation(ctx, tool, "implement", nil, &toolrejection.ToolReject{Code: "COMMAND_EFFECT_NOT_ALLOWED", Data: map[string]any{"command": "python3", "reason": "denied by workspace", "execution_outcome": "one prior effect"}}), "COMMAND_EFFECT_NOT_ALLOWED")
		if (strings.Contains(r.Copy["what"], "bundled Python")) != (tool == "python") || len(calls) != 0 {
			t.Fatalf("tool=%s copy=%+v calls=%+v", tool, r.Copy, calls)
		}
		if tool == "command" && (!strings.Contains(r.Copy["what"], "python3") || !strings.Contains(r.Copy["why"], "one prior effect")) {
			t.Fatalf("command lost step or effects: %+v", r.Copy)
		}
		if tool == "read" && !strings.Contains(r.Copy["what"], "read") {
			t.Fatalf("read feedback: %+v", r.Copy)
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
		ref, calls := requireRefusal(t, bp.RejectObservation(ctxExtAllowed, tool, "implement", map[string]any{"command": "python3 -c 'print(1)'", "python_runtime": "bundled"}, &toolrejection.ToolReject{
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
		for _, field := range []string{"what", "cause", "why", "fix", "instead"} {
			if strings.TrimSpace(ref.Copy[field]) == "" {
				t.Fatalf("tool=%s refusal missing %s: %+v", tool, field, ref.Copy)
			}
		}
	}

	// 3. Generic non-Python COMMAND_PLATFORM_UNAVAILABLE preserves empty fix/instead.
	refGeneric, _ := requireRefusal(t, bp.RejectObservation(ctxExtAllowed, "command", "implement", map[string]any{"command": "df ."}, &toolrejection.ToolReject{
		Code: "COMMAND_PLATFORM_UNAVAILABLE",
		Data: map[string]any{"command": "df", "capability": "filesystem statistics"},
	}), "COMMAND_PLATFORM_UNAVAILABLE")
	if strings.TrimSpace(refGeneric.Copy["fix"]) != "" || strings.TrimSpace(refGeneric.Copy["instead"]) != "" {
		t.Fatalf("generic COMMAND_PLATFORM_UNAVAILABLE must keep empty fix/instead: %+v", refGeneric.Copy)
	}
}
