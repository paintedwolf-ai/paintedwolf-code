package toolfeedback

import (
	"context"
	"maps"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// stockBlockPlane mirrors production policy rendering.
func stockBlockPlane(t *testing.T) *BlockPlane {
	t.Helper()
	moduleRoot := testpath.ModuleRoot()
	repoRoot := filepath.Join(moduleRoot, "..")
	testutil.FailErr(t, "install catalog", anchorcatalog.InstallFile(
		filepath.Join(moduleRoot, "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))

	l, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "loader", err)
	rs, err := l.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock", err)
	pipeline := oar.NewGuardPipeline(rs, l, oar.NewCounterStore())
	// Enable both anchors used by tool rejections.
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	pipeline.EnableAnchor(oar.AnchorToolPreInvoke)

	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	return &BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(cfg), nil)}
}

func TestRejectFromObservationInterpolatesPathAndID(t *testing.T) {
	bp := stockBlockPlane(t)

	pathErr := bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, "read", "implement", nil, &toolrejection.ToolReject{
		Code: policycode.ReadPathNotFound,
		Data: map[string]any{"path": "weather_cli/cli.py"},
	})
	if pathErr == nil {
		t.Fatal("expected READ_PATH_NOT_FOUND reject")
	}
	pathMsg := pathErr.Error()
	if strings.Contains(pathMsg, "{{ path }}") || strings.Contains(pathMsg, "{{path}}") {
		t.Fatalf("path must interpolate; got:\n%s", pathMsg)
	}
	if !strings.Contains(pathMsg, "weather_cli/cli.py") || !strings.Contains(pathMsg, "READ_PATH_NOT_FOUND") {
		t.Fatalf("reject missing path/code:\n%s", pathMsg)
	}

	idErr := bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, "terminal_send", "implement", nil, &toolrejection.ToolReject{
		Code: policycode.TerminalNotRunning,
		Data: map[string]any{"id": "65b7e1ff-ae67-46e9-b5b8-db7e5b42ef37", "reason": "not_running"},
	})
	if idErr == nil {
		t.Fatal("expected TERMINAL_NOT_RUNNING reject")
	}
	idMsg := idErr.Error()
	if strings.Contains(idMsg, "{{ id }}") || strings.Contains(idMsg, "{{id}}") {
		t.Fatalf("id must interpolate; got:\n%s", idMsg)
	}
	if !strings.Contains(idMsg, "65b7e1ff-ae67-46e9-b5b8-db7e5b42ef37") || !strings.Contains(idMsg, "TERMINAL_NOT_RUNNING") {
		t.Fatalf("reject missing id/code:\n%s", idMsg)
	}
}

func TestRejectFromObservationMCPDeclaredCodeUsesMCPCallFailed(t *testing.T) {
	bp := stockBlockPlane(t)

	err := bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, "mcp_fixture_fail_coded", "coordinator", nil, &toolrejection.ToolReject{
		Code:          policycode.McpToolError,
		MCPServerCode: "MCP_SERVER_FIXTURE_MCP_DENIED",
		Data:          map[string]any{"detail": "fixture denied", "provider": "fixture", "tool": "fail_coded"},
	})
	if err == nil {
		t.Fatal("expected MCP_CALL_FAILED reject")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Code: MCP_CALL_FAILED") || !strings.Contains(msg, "FIXTURE_MCP_DENIED") {
		t.Fatalf("want MCP_CALL_FAILED citing machine code:\n%s", msg)
	}

	err = bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, "mcp_fixture_fail_plain", "coordinator", nil, &toolrejection.ToolReject{
		Code: policycode.McpToolError,
		Data: map[string]any{"detail": "plain failure"},
	})
	if err == nil {
		t.Fatal("expected MCP_TOOL_ERROR reject")
	}
	if !strings.Contains(err.Error(), "Code: MCP_TOOL_ERROR") {
		t.Fatalf("want MCP_TOOL_ERROR:\n%s", err.Error())
	}
}

func TestRejectFromObservationFallbackPreservesTypedCause(t *testing.T) {
	bp := stockBlockPlane(t)
	bp.Renderer = nil
	reject := &toolrejection.ToolReject{
		Code: policycode.HttpRequestFailed, FailureClass: api.FailureClassOwnerError, Retryable: true,
		Data: map[string]any{"reason": "remote ended the response"},
	}
	err := bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, "http_request", "implement", nil, reject)
	if err == nil {
		t.Fatal("expected HTTP_REQUEST_FAILED reject")
	}
	if got := toolrejection.AsToolReject(err); got != reject {
		t.Fatalf("typed cause = %#v, want original reject %#v", got, reject)
	}
}

func TestHTTPRejectCopyPreservesReasonAndRetryDecision(t *testing.T) {
	bp := stockBlockPlane(t)
	recoveries := map[bool]string{}
	for _, retryable := range []bool{false, true} {
		for _, reason := range []string{"remote ended the response", "fixture permanently unavailable"} {
			reject := &toolrejection.ToolReject{Code: policycode.HttpRequestFailed, Retryable: retryable, Data: map[string]any{"reason": reason, "retryable": retryable}}
			err := bp.RejectFromObservation(t.Context(), oar.AnchorToolRejected, "http_request", "implement", nil, reject)
			if err == nil || !strings.Contains(err.Error(), reason) || toolrejection.AsToolReject(err) != reject {
				t.Fatalf("lost failure facts: %v", err)
			}
			refusal, ok := guidance.RefusalFromError(err)
			if !ok || refusal.Copy == nil || toolrejection.AsToolReject(err).Retryable != retryable {
				t.Fatalf("lost retry metadata or frozen recovery: %v", err)
			}
			recoveries[retryable] = refusal.Copy["fix"]
		}
	}
	if recoveries[false] == "" || recoveries[true] == "" || recoveries[false] == recoveries[true] {
		t.Fatalf("typed retryability did not select distinct recovery: %v", recoveries)
	}
	reject := &toolrejection.ToolReject{Code: policycode.HttpRequestHostDenied, Data: map[string]any{"reason": "loopback address was not authorized"}}
	err := bp.RejectFromObservation(t.Context(), oar.AnchorToolRejected, "http_request", "implement", nil, reject)
	if err == nil || !strings.Contains(err.Error(), "loopback address was not authorized") || toolrejection.AsToolReject(err) != reject {
		t.Fatalf("lost destination denial reason: %v", err)
	}
}

func TestFileRejectsPreserveObservedFailure(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tool := range []string{"read", "write", "diff"} {
		t.Run(tool+"/missing path", func(t *testing.T) {
			reject := &toolrejection.ToolReject{Code: policycode.ReadPathNotFound, Data: map[string]any{"path": "src/missing.py"}}
			err := bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, tool, "implement", nil, reject)
			if err == nil {
				t.Fatal("missing path must produce actionable feedback")
			}
			if !strings.Contains(err.Error(), "Code: READ_PATH_NOT_FOUND") || !strings.Contains(err.Error(), "src/missing.py") {
				t.Fatalf("missing path misreported: %v", err)
			}
			if toolrejection.AsToolReject(err) != reject {
				t.Fatalf("typed cause changed: %v", err)
			}
		})
	}
	t.Run("sed/missing match", func(t *testing.T) {
		reject := &toolrejection.ToolReject{Code: policycode.EditOldStringNotFound, Data: map[string]any{
			"path": "src/existing.py", "total_lines": 120,
		}}
		err := bp.RejectFromObservation(context.Background(), oar.AnchorToolRejected, "command", "implement", nil, reject)
		if err == nil {
			t.Fatal("missing substring must produce actionable feedback")
		}
		for _, want := range []string{"Code: EDIT_OLD_STRING_NOT_FOUND", "src/existing.py", "120 lines"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("missing substring feedback lacks %q: %v", want, err)
			}
		}
	})
}

func TestArgumentCheckFactsExcludeOperationalFailures(t *testing.T) {
	bp := stockBlockPlane(t)
	invalid := tools.ValidateCallArguments("read", map[string]any{"count": "many"}, map[string]any{
		"type": "object", "properties": map[string]any{"count": map[string]any{"type": "integer"}},
	}, tools.ToolContext{})
	if invalid == nil || !invalid.ArgumentValidation {
		t.Fatal("expected a real schema validation failure")
	}
	gc := oar.NewGuardContext()
	ApplyToolRejectObservations(gc, invalid)
	if len(gc.Invocation.ArgValidationErrors) != 1 || gc.Invocation.ArgValidationErrors[0] != invalid.Code.String() || gc.Invocation.ArgValidationReason == "" {
		t.Fatalf("[OAR-FACT-10] lost observed argument check: %#v", gc)
	}
	operational := &toolrejection.ToolReject{Code: policycode.HttpRequestFailed, Data: map[string]any{
		"reason": "response transfer interrupted", "field": "response",
		"arg_validation_reason": "untrusted metadata", "arg_validation_errors": []string{"invented"},
	}}
	gc = oar.NewGuardContext()
	ApplyToolRejectObservations(gc, operational)
	if len(gc.Invocation.ArgValidationErrors) != 0 || gc.Invocation.ArgValidationReason != "" || gc.Invocation.ArgValidationField != "" {
		t.Fatal("[OAR-FACT-10] operational failure was reported as an argument check")
	}
	err := bp.RejectFromObservation(t.Context(), oar.AnchorToolRejected, "http_request", "implement", nil, operational)
	if err == nil || toolrejection.AsToolReject(err) != operational || !strings.Contains(err.Error(), "response transfer interrupted") {
		t.Fatalf("lost operational diagnostics or typed cause: %v", err)
	}
}

func TestLaunchTimeAskRefusalReachesItsRuleAsModeDenied(t *testing.T) {
	bp := stockBlockPlane(t)
	code := policycode.CommandEffectNotAllowed
	copies := map[bool]map[string]string{}
	for _, denied := range []bool{false, true} {
		data := map[string]any{commandsurface.RejectSessionMode: string(api.SessionModeAsk), "command": "printf"}
		if denied {
			data[commandsurface.RejectSessionMode] = string(api.SessionModeAgent)
			data[commandsurface.RejectModeDenied] = true
		}
		gc := oar.NewGuardContext()
		gc.ObserveToolCall("command", nil)
		ApplyToolRejectObservations(gc, &toolrejection.ToolReject{Code: code, Data: data})
		if gc.Rejection.ModeDenied != denied {
			t.Fatalf("denied=%t observed ModeDenied=%t", denied, gc.Rejection.ModeDenied)
		}
		result, err := bp.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
		testutil.FailErr(t, "evaluate Ask refusal", err)
		if result.Decision == nil || result.Decision.Code.String() != code.String() || len(result.Decision.Copy) == 0 {
			t.Fatalf("Ask refusal resolved as %+v", result.Decision)
		}
		copies[denied] = result.Decision.Copy
	}
	if maps.Equal(copies[false], copies[true]) {
		t.Fatal("Ask refusal copy ignores launch-time Ask authority")
	}
}

func TestApplyToolRejectObservationsDoesNotClassifyMCPByNamePrefix(t *testing.T) {
	nonMCP := oar.NewGuardContext()
	nonMCP.ObserveToolCall("mcp_local_helper", nil)
	ApplyToolRejectObservations(nonMCP, &toolrejection.ToolReject{
		Code: policycode.ReadPathNotFound,
		Data: map[string]any{"path": "missing.txt"},
	})
	if nonMCP.MCP.MCPErrorCode != "" {
		t.Fatalf("non-MCP tool with mcp_ prefix set MCPErrorCode = %q, want empty", nonMCP.MCP.MCPErrorCode)
	}

	cataloged := oar.NewGuardContext()
	cataloged.ObserveToolCall("custom_alias", nil)
	cataloged.MCP.MCPServerID = "fixture"
	ApplyToolRejectObservations(cataloged, &toolrejection.ToolReject{
		Code: policycode.HttpRequestFailed,
		Data: map[string]any{"detail": "timed out"},
	})
	if cataloged.MCP.MCPErrorCode != policycode.HttpRequestFailed.String() || cataloged.MCP.MCPCallOK {
		t.Fatalf("cataloged MCP tool got code=%q ok=%v, want %q/false", cataloged.MCP.MCPErrorCode, cataloged.MCP.MCPCallOK, policycode.HttpRequestFailed.String())
	}

	serverCoded := oar.NewGuardContext()
	serverCoded.ObserveToolCall("custom_alias", nil)
	ApplyToolRejectObservations(serverCoded, &toolrejection.ToolReject{
		Code:          policycode.McpToolError,
		MCPServerCode: "MCP_SERVER_DENIED",
		Data:          map[string]any{"detail": "denied"},
	})
	if serverCoded.MCP.MCPErrorCode != "MCP_SERVER_DENIED" || serverCoded.ObservedRejectCode != policycode.McpCallFailed {
		t.Fatalf("server-coded reject got mcpCode=%q rejectCode=%q", serverCoded.MCP.MCPErrorCode, serverCoded.ObservedRejectCode)
	}

	serverIdentified := oar.NewGuardContext()
	serverIdentified.ObserveToolCall("custom_alias", nil)
	ApplyToolRejectObservations(serverIdentified, &toolrejection.ToolReject{
		Code:        policycode.McpTransportUnavailable,
		MCPServerID: "fixture",
		Data:        map[string]any{"detail": "breaker open"},
	})
	if serverIdentified.MCP.MCPServerID != "fixture" || serverIdentified.MCP.MCPErrorCode != policycode.McpTransportUnavailable.String() || serverIdentified.MCP.MCPCallOK {
		t.Fatalf("server-identified reject got server=%q code=%q ok=%v", serverIdentified.MCP.MCPServerID, serverIdentified.MCP.MCPErrorCode, serverIdentified.MCP.MCPCallOK)
	}

	prefixOnly := oar.NewGuardContext()
	prefixOnly.ObserveToolCall("read", nil)
	ApplyToolRejectObservations(prefixOnly, &toolrejection.ToolReject{
		Code: policycode.McpTransportUnavailable,
		Data: map[string]any{"detail": "not from mcp"},
	})
	if prefixOnly.MCP.MCPErrorCode != "" {
		t.Fatalf("MCP_ prefix without structured MCP identity set MCPErrorCode = %q, want empty", prefixOnly.MCP.MCPErrorCode)
	}
}

func TestAskModeDatabaseChangeRefusalRendersThroughBlockPlane(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tc := range []struct {
		name       string
		modeDenied bool
	}{
		{name: "ask_mode", modeDenied: false},
		{name: "upgraded_agent_mode", modeDenied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := map[string]any{
				"command":            "sqlite3",
				"change_in_ask_mode": true,
				"database_relation":  "hidden_table",
			}
			if tc.modeDenied {
				data[commandsurface.RejectSessionMode] = string(api.SessionModeAgent)
				data[commandsurface.RejectModeDenied] = true
			}
			reject := &toolrejection.ToolReject{
				Code:       policycode.SessionAskModeActive,
				Data:       data,
				NoFallback: true,
				DatabaseRecovery: func(context.Context, string, string) (toolrejection.DatabaseRecovery, bool) {
					return toolrejection.DatabaseRecovery{Relation: "workers"}, true
				},
			}
			err := bp.RejectObservation(t.Context(), "command", "coordinator", nil, reject)
			refusal, ok := guidance.RefusalFromError(err)
			if !ok || refusal.Code() != policycode.SessionAskModeActive || len(refusal.Copy) == 0 || strings.TrimSpace(refusal.Body) == "" {
				t.Fatalf("refusal = %v, want rendered %s with policy copy", err, policycode.SessionAskModeActive)
			}
			if strings.Contains(refusal.Body, "hidden_table") {
				t.Fatalf("unscrubbed database_relation leaked into refusal body: %s", refusal.Body)
			}
		})
	}
}

func TestWorkflowTransitionNotArmedRendersObservedPhase(t *testing.T) {
	bp := stockBlockPlane(t)
	reject := &toolrejection.ToolReject{
		Code: policycode.WorkflowTransitionNotArmed,
		Data: map[string]any{
			"phase":           "plan",
			"blocked":         "fanout_planned",
			"next_phase_open": false,
		},
	}
	err := bp.RejectObservation(t.Context(), "command", "coordinator", nil, reject)
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code() != policycode.WorkflowTransitionNotArmed {
		t.Fatalf("refusal = %v, want %s", err, policycode.WorkflowTransitionNotArmed)
	}
	if !strings.Contains(refusal.Body, "in phase `plan`") {
		t.Fatalf("refusal body lost phase name: %s", refusal.Body)
	}
}
