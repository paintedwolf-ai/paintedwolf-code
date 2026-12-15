package toolfeedback

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
			reject: &toolrejection.ToolReject{Code: "COMMAND_FAILURE_LOOP", Data: map[string]any{
				"command": "cargo test", "count": 3,
			}},
			want: []string{"cargo test", "failed 3 times", "Change the command"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: "COMMAND_NOT_FOUND", Data: map[string]any{
				"command": "missing-tool",
			}},
			want: []string{"missing-tool", "could not be resolved"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: "COMMAND_PWD_NOT_CWD", Data: map[string]any{
				"command": "go mod tidy", "cwd": "@app/src", "pwd": "@app/src/subdir",
			}},
			want: []string{"env.PWD", "@app/src/subdir", "resolved working directory"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: "COMMAND_IN_FLIGHT", Data: map[string]any{
				"handles": []string{"command-1"}, "handles_text": "command-1",
			}},
			want: []string{"command-1", "job.output"},
		},
		{
			tool: "command",
			reject: &toolrejection.ToolReject{Code: "COMMAND_DUPLICATE_RUNNING", Data: map[string]any{
				"handles": []string{"command-1"}, "handles_text": "command-1",
			}},
			want: []string{"command-1", "does not establish exit"},
		},
		{
			tool:   "command",
			reject: &toolrejection.ToolReject{Code: "COMMAND_CONCURRENCY_CAP_REACHED", Data: map[string]any{"max_awaited": 4, "count": 4, "live_command_handles": []string{"awaited-command-7"}}},
			want:   []string{"4", "awaited-command-7"},
		},
		{
			tool:   "command",
			reject: &toolrejection.ToolReject{Code: "SANDBOX_TRY_LOOPBACK_CONNECT", Data: map[string]any{"port": uint16(8080), "url": "http://127.0.0.1:8080/health"}},
			want:   []string{"capability_request.loopback_connect", "8080"},
		},
		{
			tool:   "command",
			reject: &toolrejection.ToolReject{Code: "HTTP_REQUEST_HOST_DENIED", Data: map[string]any{"host": "api.example.test"}},
			want:   []string{"The HTTP destination was not authorized"},
		},
		{
			tool: "wait", reject: &toolrejection.ToolReject{Code: "TOOL_ARGS_INVALID", Data: map[string]any{
				"tool": "wait", "argument_schema_tool": "wait", "field": "conditions", "reason": "watch-1 is a watch handle",
				"replacement_args_json": `{"until_complete":true,"conditions":[{"kind":"watch_match","handles":["watch-1"]}]}`,
			}},
			want: []string{"watch_match", "watch-1", "until_complete"},
		},
		{
			tool:   "wait",
			reject: &toolrejection.ToolReject{Code: "WAIT_CONDITION_NOT_ALLOWED", Data: map[string]any{"condition": "process_done", "profile": "implement", "wait_allowed_conditions": []string{"timer"}}},
			want:   []string{"process_done", "implement", "timer"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.reject.Code, func(t *testing.T) {
			ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{tc.tool, "recall", "command_stop"}).WithRecallViews(map[string]bool{"job.output": true}))
			err := bp.RejectObservation(ctx, tc.tool, "implement", map[string]any{}, tc.reject)
			if err == nil {
				t.Fatalf("%s produced no Decision — the agent would receive the bare code", tc.reject.Code)
			}
			msg := err.Error()
			if msg == tc.reject.Code {
				t.Fatalf("%s rendered as its own bare code", tc.reject.Code)
			}
			for _, want := range append([]string{"Rejected:", "Code: " + tc.reject.Code}, tc.want...) {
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
		Code: "WRITE_SCOPE_DENIED",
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
			err := bp.RejectObservation(context.Background(), "command", "implement", nil, &toolrejection.ToolReject{Code: code})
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

func TestDuplicateCommandRecoveryRequiresOfferedControlsAndObservedExit(t *testing.T) {
	bp := stockBlockPlane(t)
	recallModes := []struct {
		name     string
		offer    bool
		grantJob bool
	}{
		{name: "no_recall", offer: false, grantJob: false},
		{name: "recall_withheld_job_output", offer: true, grantJob: false},
		{name: "recall_granted_job_output", offer: true, grantJob: true},
	}
	for _, tool := range []string{"command", "verify"} {
		for _, rm := range recallModes {
			for _, offerStop := range []bool{false, true} {
				names := []string{}
				if rm.offer {
					names = append(names, "recall")
				}
				if offerStop {
					names = append(names, "command_stop")
				}
				reach := toolreach.Offered(names)
				if rm.offer {
					views := map[string]bool{}
					if rm.grantJob {
						views["job.output"] = true
					}
					reach = reach.WithRecallViews(views)
				}
				ctx := toolreach.WithRequest(t.Context(), reach)
				err := bp.RejectObservation(ctx, tool, "implement", nil, &toolrejection.ToolReject{
					Code: "COMMAND_DUPLICATE_RUNNING", Data: map[string]any{"handles_text": "command-1"},
				})
				if err == nil {
					t.Fatal("duplicate command was not rejected")
				}
				text := err.Error()
				if strings.Contains(text, "command_output") {
					t.Errorf("retired command_output rendered for %s/%s/stop=%v: %s", tool, rm.name, offerStop, text)
				}
				if strings.Contains(text, "job.output") != rm.grantJob {
					t.Errorf("job.output for %s/%s/stop=%v: %s", tool, rm.name, offerStop, text)
				}
				if !rm.grantJob && !strings.Contains(text, "Wait for the existing job's observed exit.") {
					t.Errorf("missing unavailable/withheld fallback for %s/%s/stop=%v: %s", tool, rm.name, offerStop, text)
				}
				if strings.Contains(text, "`command_stop(") != offerStop {
					t.Errorf("command_stop for %s/%s/stop=%v: %s", tool, rm.name, offerStop, text)
				}
				for _, required := range []string{"command-1", "does not establish exit"} {
					if !strings.Contains(text, required) {
						t.Errorf("missing %q for %s/%s/stop=%v: %s", required, tool, rm.name, offerStop, text)
					}
				}
			}
		}
	}
}
