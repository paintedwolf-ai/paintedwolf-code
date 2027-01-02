package toolfeedback

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCommandSurfaceRejectsRenderGuidance(t *testing.T) {
	bp := stockBlockPlane(t)
	cases := []struct {
		tool   string
		reject *toolrejection.ToolReject
		want   []string
	}{
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: policycode.CommandFailureLoop, Data: map[string]any{
				"command": "cargo test", "count": 3,
			}},
			want: []string{"cargo test", "failed 3 times", "Change the command"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: policycode.CommandNotFound, Data: map[string]any{
				"command": "missing-tool",
			}},
			want: []string{"missing-tool", "could not be resolved"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: policycode.CommandInFlight, Data: map[string]any{
				"live_command_handles": []string{"command-1"}, "handles_text": "command-1",
			}},
			want: []string{"command-1"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: policycode.CommandDuplicateRunning, Data: map[string]any{
				"live_command_handles": []string{"command-1"}, "handles_text": "command-1",
			}},
			want: []string{"command-1", "does not establish exit"},
		},
		{
			tool:   "command",
			reject: &toolrejection.ToolReject{Code: policycode.CommandConcurrencyCapReached, Data: map[string]any{"max_awaited": 4, "count": 4, "live_command_handles": []string{"awaited-command-7"}}},
			want:   []string{"4", "awaited-command-7"},
		},
		{
			tool:   "command",
			reject: &toolrejection.ToolReject{Code: policycode.SandboxTryLoopbackConnect, Data: map[string]any{"port": uint16(8080), "url": "http://127.0.0.1:8080/health"}},
			want:   []string{"capability_request.loopback_connect", "8080"},
		},
		{
			tool:   "command",
			reject: &toolrejection.ToolReject{Code: policycode.HttpRequestHostDenied, Data: map[string]any{"host": "api.example.test"}},
			want:   []string{"The HTTP destination was not authorized"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.reject.Code.String(), func(t *testing.T) {
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{tc.tool}))
			err := bp.RejectObservation(ctx, tc.tool, "implement", map[string]any{}, tc.reject)
			if err == nil {
				t.Fatalf("%s produced no Decision — the agent would receive the bare code", tc.reject.Code)
			}
			msg := err.Error()
			if msg == tc.reject.Code.String() {
				t.Fatalf("%s rendered as its own bare code", tc.reject.Code)
			}
			for _, want := range append([]string{"Rejected:", "Code: " + tc.reject.Code.String()}, tc.want...) {
				if !strings.Contains(msg, want) {
					t.Fatalf("%s reject missing %q in:\n%s", tc.reject.Code, want, msg)
				}
			}
			if strings.Contains(msg, "{{") || strings.Contains(msg, "{%") {
				t.Fatalf("%s left template syntax unrendered:\n%s", tc.reject.Code, msg)
			}
		})
	}
}

// Write-scope rejections outrank sandbox capability guidance.
func TestWriteScopeRedirectNotStolenBySandboxCapability(t *testing.T) {
	bp := stockBlockPlane(t)
	err := bp.RejectObservation(context.Background(), "command", "coordinator", map[string]any{
		"command": "python3 > detection-packs-catalog.json",
	}, &toolrejection.ToolReject{
		Code: policycode.WriteScopeDenied,
		Data: map[string]any{
			"kind":          "redirect",
			"path":          "detection-packs-catalog.json",
			"tool":          "command",
			"profile":       "coordinator",
			"patterns_list": "- `.paintedwolf/blueprints/**`",
		},
	})
	if err == nil {
		t.Fatal("expected WRITE_SCOPE_DENIED Decision")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Code: WRITE_SCOPE_DENIED") {
		t.Fatalf("want WRITE_SCOPE_DENIED, got:\n%s", msg)
	}
	if strings.Contains(msg, "SANDBOX_") {
		t.Fatalf("WRITE_SCOPE_DENIED was stolen by a SANDBOX_* unit:\n%s", msg)
	}
	if !strings.Contains(msg, "redirect") && !strings.Contains(msg, "tail") {
		t.Fatalf("want redirect/write-scope guidance, got:\n%s", msg)
	}
}

func TestSandboxCapabilityRejectsRenderGuidance(t *testing.T) {
	bp := stockBlockPlane(t)
	codes := []string{
		"SANDBOX_APPROVAL_UNAVAILABLE",
		"SANDBOX_CAPABILITY_REQUEST_INVALID",
		"SANDBOX_CONTROL_PLANE_DENIED",
		"SANDBOX_DIRECT_IP_AUTHORIZATION_CHANGED",
		"SANDBOX_DIRECT_IP_REQUEST_INVALID",
		"SANDBOX_SOCKET_PATH_CHANGED",
		"SANDBOX_SOCKET_PATH_INVALID",
		"SANDBOX_SOCKET_PATH_LIMIT",
		"SANDBOX_SOCKET_PATH_NOT_FOUND",
		"SANDBOX_SOCKET_PATH_NOT_SOCKET",
		"SANDBOX_SOCKET_PATH_REFUSED",
		"SANDBOX_TRY_LOOPBACK_CONNECT",
	}
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			err := bp.RejectObservation(context.Background(), "command", "implement", nil, &toolrejection.ToolReject{Code: policycodetest.Resolve(t, code)})
			if err == nil {
				t.Fatalf("%s produced no Decision — the agent would receive the bare code", code)
			}
			msg := err.Error()
			if msg == code {
				t.Fatalf("%s rendered as its own bare code", code)
			}
			if !strings.Contains(msg, "Rejected:") || !strings.Contains(msg, "Code: "+code) {
				t.Fatalf("%s reject missing envelope:\n%s", code, msg)
			}
			if strings.Contains(msg, "{{") || strings.Contains(msg, "{%") {
				t.Fatalf("%s left template syntax unrendered:\n%s", code, msg)
			}
		})
	}
}

// A refusal for a command that still runs offers to wait for it, read its
// output and stop it, each naming that command, exactly when the request can.
func TestRunningCommandRefusalsOfferCallsOnThatCommand(t *testing.T) {
	const running = "3f0c9a52-6d1e-4b7a-9c58-2e4f7b81d603"
	bp := stockBlockPlane(t)
	for _, code := range []policycode.Code{policycode.CommandDuplicateRunning, policycode.CommandInFlight, policycode.CommandConcurrencyCapReached} {
		for mask := range 32 {
			offered, known := mask&1 != 0, mask&2 != 0
			programs := map[string]bool{"wait": mask&4 != 0, "kill": mask&8 != 0, "sqlite3": mask&16 != 0}
			modes := map[string]map[string]bool{
				"wait": {"jobs": programs["wait"]}, "kill": {"default": programs["kill"]}, "sqlite3": {"query": programs["sqlite3"]},
			}
			var names []string
			if offered {
				names = []string{"command"}
			}
			data := map[string]any{"handles_text": running}
			if known {
				data["live_command_handles"] = []string{running}
			}
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names).
				WithProgramTable(promptstest.DatabasePrograms(recordrelations.Reach{}, programs, modes)))
			err := bp.RejectObservation(ctx, "command", "implement", nil, &toolrejection.ToolReject{Code: code, Data: data})
			ref, ok := guidance.RefusalFromError(err)
			if !ok || ref.Code() != code {
				t.Fatalf("missing refusal %s: %v", code, err)
			}
			calls, _ := ref.Facts.FeedbackFor(code).Details[api.ToolFeedbackNextCalls].([]toolreach.Call)
			named := map[string]bool{}
			for _, call := range calls {
				named[call.Program] = true
				if written, _ := call.Args["command"].(string); call.Partial || !strings.Contains(written, running) || !strings.Contains(err.Error(), call.Text()) {
					t.Errorf("%s: call does not act on the running command: %+v", code, call)
				}
			}
			for program, reachable := range programs {
				if want := offered && known && reachable; named[program] != want {
					t.Errorf("%s offered=%v known=%v: %s is named=%v, want %v", code, offered, known, program, named[program], want)
				}
			}
		}
	}
}
