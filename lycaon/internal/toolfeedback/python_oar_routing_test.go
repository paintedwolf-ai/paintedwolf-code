package toolfeedback

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func requireRefusal(t *testing.T, err error, wantCode policycode.Code) (*guidance.Refusal, []toolreach.Call) {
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
		Code: policycode.CommandEffectNotAllowed,
		Data: map[string]any{
			"source_line":             2,
			"source_column":           1,
			"prior_completed_effects": 1,
		},
	})
	refusal, calls := requireRefusal(t, err, policycode.CommandEffectNotAllowed)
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
				Code: policycode.HttpRequestHostDenied,
				Data: map[string]any{
					"rejection_reason":        "egress destination not approved.",
					"http_requests_started":   1,
					"http_responses_received": 0,
					"held_operation_id":       "hold-http-42",
				},
			})
			refusal, calls := requireRefusal(t, err, policycode.HttpRequestHostDenied)
			if len(calls) != 0 {
				t.Fatalf("HTTP denial must not offer tool-switch next_calls: %+v", calls)
			}
			// Typed pending_held_operation_id observation is published without
			// formatting an English sentence into rejection_reason.
			gcCheck := oar.NewGuardContext()
			gcCheck.ObserveToolCall(toolName, nil)
			gcCheck.ObservationData = map[string]any{"rejection_reason": "egress destination not approved."}
			publishPythonOARFacts(gcCheck, &toolrejection.ToolReject{
				Code: policycode.HttpRequestHostDenied,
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
				Code: policycode.CommandEffectNotAllowed,
				Data: map[string]any{
					"read_only":     true,
					"source_line":   4,
					"source_column": 2,
				},
			})
			refusal, calls := requireRefusal(t, err, policycode.CommandEffectNotAllowed)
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
		if needsPythonOARRecovery(gc, &toolrejection.ToolReject{Code: policycode.CommandEffectNotAllowed}) {
			t.Fatalf("needsPythonOARRecovery must not match unrelated tool %q on shared code", unrelated)
		}
	}

	// Posture negative control: profile name containing "readonly" alone does NOT trigger isReadOnlyPosture.
	gcProfileNameOnly := oar.NewGuardContext()
	gcProfileNameOnly.Session.PermissionProfile = "custom_readonly_label"
	if isReadOnlyPosture(gcProfileNameOnly, &toolrejection.ToolReject{Code: policycode.CommandEffectNotAllowed}) {
		t.Fatal("isReadOnlyPosture must not infer read-only from profile name substring")
	}
}

func TestSharedEffectDenialUsesInvokedTool(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tool := range []string{"python", "command", "read"} {
		ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"python", "command", "read"}))
		r, calls := requireRefusal(t, bp.RejectObservation(ctx, tool, "implement", nil, &toolrejection.ToolReject{Code: policycode.CommandEffectNotAllowed, Data: map[string]any{"command": "python3", "reason": "denied by workspace", "execution_outcome": "one prior effect"}}), policycode.CommandEffectNotAllowed)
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
