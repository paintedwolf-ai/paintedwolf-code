package toolfeedback

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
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
			reject: &toolrejection.ToolReject{Code: policycode.CommandPwdNotCwd, Data: map[string]any{
				"command": "go mod tidy", "cwd": "@app/src", "pwd": "@app/src/subdir",
			}},
			want: []string{"env.PWD", "@app/src/subdir", "resolved working directory"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: policycode.CommandInFlight, Data: map[string]any{
				"live_command_handles": []string{"command-1"}, "handles_text": "command-1",
			}},
			want: []string{"command-1", "command_output"},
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
		{
			tool: "wait", reject: &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{
				"tool": "wait", "argument_schema_tool": "wait", "field": "conditions", "reason": "watch_handle=watch-1",
				"replacement_args_json": `{"until_complete":true,"conditions":[{"kind":"watch_match","handles":["watch-1"]}]}`,
			}},
			want: []string{"watch_match", "watch-1", "until_complete"},
		},
		{
			tool:   "wait",
			reject: &toolrejection.ToolReject{Code: policycode.WaitConditionNotAllowed, Data: map[string]any{"condition": "process_done", "profile": "implement", "wait_allowed_conditions": []string{"timer"}}},
			want:   []string{"process_done", "implement", "timer"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.reject.Code.String(), func(t *testing.T) {
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{tc.tool, "command_output"}))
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
		"command": "python3", "stdout_to": "detection-packs-catalog.json",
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
	if !strings.Contains(msg, "stdout_to") && !strings.Contains(msg, "redirect") && !strings.Contains(msg, "tail") {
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

func TestDuplicateCommandRecoveryTargetsOnlyKnownJobs(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, code := range []policycode.Code{policycode.CommandDuplicateRunning, policycode.CommandInFlight} {
		for mask := 0; mask < 16; mask++ {
			var names []string
			if mask&1 != 0 {
				names = append(names, "command_output")
			}
			if mask&2 != 0 {
				names = append(names, "command")
			}
			data := map[string]any{"handles_text": "command-1"}
			if mask&4 != 0 {
				data["live_command_handles"] = []string{"command-1"}
			}
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered(names).WithPrograms(func(name string) bool { return name == "kill" && mask&8 != 0 }))
			err := bp.RejectObservation(ctx, "command", "implement", nil, &toolrejection.ToolReject{Code: code, Data: data})
			ref, ok := guidance.RefusalFromError(err)
			if !ok || ref.Code() != code {
				t.Fatalf("missing refusal %s: %v", code, err)
			}
			calls, _ := ref.Facts.FeedbackFor(code).Details[api.ToolFeedbackNextCalls].([]toolreach.Call)
			var reads, stops bool
			for _, call := range calls {
				switch call.Tool {
				case "command_output":
					reads = true
					if call.Partial || call.Args["handle"] != "command-1" || call.Args["cursor"] != 0 {
						t.Errorf("invalid read: %+v", call)
					}
				case "command":
					stops = true
					if call.Partial || call.Args["command"] != toolreach.ProgramCall("kill", "command-1").Args["command"] {
						t.Errorf("invalid stop: %+v", call)
					}
				}
			}
			if reads != (mask&5 == 5) || stops != (mask&14 == 14) {
				t.Errorf("%s offered=%v mask=%d: %+v", code, names, mask, calls)
			}
		}
	}
}
