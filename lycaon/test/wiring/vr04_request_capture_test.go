package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type capturedRequestMetrics struct {
	Scenario     string `json:"scenario"`
	SystemBytes  int    `json:"system_bytes"`
	MessageBytes int    `json:"message_bytes"`
	ToolBytes    int    `json:"tool_bytes"`
	TotalBytes   int    `json:"total_bytes"`
	MessageCount int    `json:"message_count"`
	ToolCount    int    `json:"tool_count"`
}

func measureCompletionRequest(scenario string, req modelcall.CompletionRequest) capturedRequestMetrics {
	sysBytes := len(req.SystemPrompt())
	msgRaw, _ := json.Marshal(req.Messages)
	toolRaw, _ := json.Marshal(req.Tools)
	return capturedRequestMetrics{
		Scenario:     scenario,
		SystemBytes:  sysBytes,
		MessageBytes: len(msgRaw),
		ToolBytes:    len(toolRaw),
		TotalBytes:   sysBytes + len(msgRaw) + len(toolRaw),
		MessageCount: len(req.Messages),
		ToolCount:    len(req.Tools),
	}
}

// TestVR04_ProviderCapturedOutgoingRequests captures actual complete outgoing
// provider requests (system + messages + projected tool schemas) across matched
// VR04 qualification scenarios and optionally writes JSON when VR04_CAPTURE_OUT
// is set.
func TestVR04_ProviderCapturedOutgoingRequests(t *testing.T) {
	t.Setenv("LYCAON_BYPASS_APPROVALS", "1")
	results := make([]capturedRequestMetrics, 0, 10)

	// 1. Ordinary no-job/no-repair + pending MID_TURN_NOTE_UNGROUNDED + mixed/six-record closeout
	t.Run("ordinary_repair_and_mixed_closeout", func(t *testing.T) {
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("a\nb\n"), 0o644))
		vr04WriteScript(t, projDir, "full.sh", "#!/bin/sh\necho 'fail'; exit 1\n")
		vr04WriteScript(t, projDir, "sub.sh", "#!/bin/sh\necho 'pass'; exit 0\n")

		var h *Harness
		script := &vr04ScriptLLM{steps: []vr04Step{
			vr04ProbeSourceStep("cap-probe"),
			vr04BindObjectiveStep("cap-prog", "Run full check", "sh full.sh", "full"),
			{
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "cap-full", Name: "command", Args: map[string]any{"command": "sh full.sh", "verification": true, "objective_id": "p2"}}}
				},
			},
			{
				// Uncited note triggers pending MID_TURN_NOTE_UNGROUNDED on the next request!
				text: func(modelcall.CompletionRequest) string { return "Full check failed; running subset." },
				calls: func(modelcall.CompletionRequest) []wire.ToolCall {
					return []wire.ToolCall{{ID: "cap-sub1", Name: "command", Args: map[string]any{"command": "sh sub.sh", "verification": true, "objective_id": "p2"}}}
				},
			},
			{
				// Request 3 has pending MID_TURN_NOTE_UNGROUNDED with repair token!
				text: func(req modelcall.CompletionRequest) string {
					tok := extractRepairToken(req)
					handle := lastObservedHandle(req)
					return "[repair-note: " + tok + "]\nFull check failed [" + handle + "]; running subset."
				},
			},
			// Add 4 more scoped runs to reach 6 total verification attempts for six-record closeout.
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "cap-sub2", Name: "command", Args: map[string]any{"command": "sh sub.sh", "verification": true, "objective_id": "p2"}}}
			}},
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "cap-sub3", Name: "command", Args: map[string]any{"command": "sh sub.sh", "verification": true, "objective_id": "p2"}}}
			}},
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "cap-sub4", Name: "command", Args: map[string]any{"command": "sh sub.sh", "verification": true, "objective_id": "p2"}}}
			}},
			{calls: func(modelcall.CompletionRequest) []wire.ToolCall {
				return []wire.ToolCall{{ID: "cap-sub5", Name: "command", Args: map[string]any{"command": "sh sub.sh", "verification": true, "objective_id": "p2"}}}
			}},
			{
				text: func(req modelcall.CompletionRequest) string {
					handle := lastObservedHandle(req)
					return "Full check failed; five subset checks passed [" + handle + "].\n[verify: blocked]"
				},
			},
		}}

		h = BuildForTest(t, WithLLMClient(script))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)
		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "Run full check and subsets.")
		testutil.FailErr(t, "prompt", err)

		reqs := script.snapshotRequests()
		if len(reqs) < 9 {
			t.Fatalf("expected >=9 captured requests, got %d", len(reqs))
		}
		results = append(results, measureCompletionRequest("ordinary_no_job_no_repair", reqs[0]))
		for _, r := range reqs {
			for _, m := range r.Messages {
				if strings.Contains(m.Content, "MID_TURN_NOTE_UNGROUNDED") {
					results = append(results, measureCompletionRequest("mid_turn_ungrounded_with_token", r))
					goto foundRepair
				}
			}
		}
	foundRepair:
		results = append(results, measureCompletionRequest("mixed_six_record_closeout", reqs[len(reqs)-1]))
	})

	// 2. WAIT_HIDDEN_TEXT
	t.Run("wait_hidden_text", func(t *testing.T) {
		var captured []modelcall.CompletionRequest
		inner := &stackScriptLLM{steps: []stackStep{
			commandStep("", "cat -n notes.txt"),
			waitStep("Uncited wait narration."),
			waitStep(""),
			{text: "Done [notes.txt:1]."},
		}}
		capLLM := &vr04CaptureWrapperLLM{inner: inner, out: &captured}
		projDir := t.TempDir()
		testutil.FailErr(t, "seed notes.txt", os.WriteFile(filepath.Join(projDir, "notes.txt"), []byte("first\nsecond\n"), 0o644))
		h := BuildForTest(t, WithLLMClient(capLLM))
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, projDir)
		testutil.FailErr(t, "create session", err)
		AttachDefaultAmbient(t, h, t.Context(), sess.ID)
		_, err = h.Sessions.Manager.Submissions.Prompt(t.Context(), sess.ID, "inspect")
		testutil.FailErr(t, "prompt", err)

		for _, r := range captured {
			for _, m := range r.Messages {
				if strings.Contains(m.Content, "WAIT_HIDDEN_TEXT") {
					results = append(results, measureCompletionRequest("wait_hidden_text", r))
					break
				}
			}
		}
	})

	raw, err := json.MarshalIndent(results, "", "  ")
	testutil.FailErr(t, "marshal captured requests", err)
	if outPath := strings.TrimSpace(os.Getenv("VR04_CAPTURE_OUT")); outPath != "" {
		testutil.FailErr(t, "write VR04_CAPTURE_OUT", os.WriteFile(outPath, raw, 0o644))
	}
	t.Logf("VR04_PROVIDER_CAPTURE_BEGIN\n%s\nVR04_PROVIDER_CAPTURE_END", string(raw))
}

type vr04CaptureWrapperLLM struct {
	inner modelcall.LLMClient
	out   *[]modelcall.CompletionRequest
}

func (w *vr04CaptureWrapperLLM) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	*w.out = append(*w.out, req)
	return w.inner.Complete(ctx, req)
}

func (w *vr04CaptureWrapperLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	*w.out = append(*w.out, req)
	return w.inner.Stream(ctx, req)
}

var _ = fmt.Sprintf
