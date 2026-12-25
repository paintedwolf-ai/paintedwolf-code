package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
	"github.com/lycaon/lycaon/test/wiring"
)

type openAIToolCallSpec struct {
	ID   string
	Name string
	Args map[string]any
}

func writeOpenAIMultiToolOrTextResponse(w http.ResponseWriter, rawReq []byte, id string, res *promptcachesim.SimResult, calls []openAIToolCallSpec, text string) {
	isStream := strings.Contains(string(rawReq), `"stream":true`)
	usage := map[string]any{
		"prompt_tokens":     res.Bins.TotalInput,
		"completion_tokens": 24,
		"prompt_tokens_details": map[string]any{
			"cached_tokens": res.Bins.Read,
		},
	}
	finishReason := "stop"
	if isStream {
		w.Header().Set("content-type", "text/event-stream")
		delta := map[string]any{"role": "assistant"}
		if len(calls) > 0 {
			wireCalls := make([]map[string]any, 0, len(calls))
			for idx, c := range calls {
				rawArgs, _ := json.Marshal(c.Args)
				wireCalls = append(wireCalls, map[string]any{
					"index": idx,
					"id":    c.ID,
					"type":  "function",
					"function": map[string]any{
						"name":      c.Name,
						"arguments": string(rawArgs),
					},
				})
			}
			delta["tool_calls"] = wireCalls
			finishReason = "tool_calls"
		} else {
			delta["content"] = text
		}
		frame, _ := json.Marshal(map[string]any{
			"id": id,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finishReason,
			}},
			"usage": usage,
		})
		_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", frame)
		return
	}
	w.Header().Set("content-type", "application/json")
	msg := map[string]any{"role": "assistant"}
	if len(calls) > 0 {
		wireCalls := make([]map[string]any, 0, len(calls))
		for _, c := range calls {
			rawArgs, _ := json.Marshal(c.Args)
			wireCalls = append(wireCalls, map[string]any{
				"id":   c.ID,
				"type": "function",
				"function": map[string]any{
					"name":      c.Name,
					"arguments": string(rawArgs),
				},
			})
		}
		msg["content"] = ""
		msg["tool_calls"] = wireCalls
		finishReason = "tool_calls"
	} else {
		msg["content"] = text
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id": id,
		"choices": []map[string]any{{
			"index":         0,
			"message":       msg,
			"finish_reason": finishReason,
		}},
		"usage": usage,
	})
}

// submitSessionPrompt runs one prompt. Submission holds the whole turn, so a
// failure reports how far the turn came.
func submitSessionPrompt(t *testing.T, ctx context.Context, h *wiring.Harness, sessID, prompt string, progress func() int) {
	t.Helper()
	if _, err := h.Sessions.Manager.Submissions.Prompt(ctx, sessID, prompt); err != nil {
		t.Fatalf("submit prompt to session %s: %v (%s)", sessID, err, sessionProgress(ctx, h, sessID, progress))
	}
}

// sessionProgress describes how far a session came, also after its context ended.
func sessionProgress(ctx context.Context, h *wiring.Harness, sessID string, progress func() int) string {
	calls := -1
	if progress != nil {
		calls = progress()
	}
	msgs, _ := h.Store.Transcript.GetMessages(context.WithoutCancel(ctx), sessID)
	return fmt.Sprintf("progress=%d messages=%d lastRecall={%s}", calls, len(msgs), lastRecallDiagnostic(msgs))
}

// awaitSessionSettled waits until the coordinator loop holds no running
// prompt, active turn or pending wake for the session, then requires the
// scripted final reply in its transcript. progress, when set, is reported if
// the session context ends first.
func awaitSessionSettled(t *testing.T, ctx context.Context, h *wiring.Harness, sessID, final string, progress func() int) []api.Message {
	t.Helper()
	loop := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
	testutil.WaitFor(t, "session "+sessID+" settled", func() bool {
		if err := ctx.Err(); err != nil {
			t.Fatalf("session %s did not settle: %v (%s)", sessID, err, sessionProgress(ctx, h, sessID, progress))
		}
		return !loop.Admission.PromptExecutionActive(sessID) && !loop.Turns.Active(sessID) && !loop.Nudges.HasPendingLoopWakes(sessID)
	})
	msgs, err := h.Store.Transcript.GetMessages(ctx, sessID)
	testutil.FailErr(t, "get transcript", err)
	if !slices.ContainsFunc(msgs, func(m api.Message) bool {
		return m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, final)
	}) {
		t.Fatalf("session %s settled without its final reply %q (messages=%d lastRecall={%s})", sessID, final, len(msgs), lastRecallDiagnostic(msgs))
	}
	return msgs
}

// lastRecallDiagnostic returns a concise summary of the most recent recall tool
// result for failure diagnosis.
func lastRecallDiagnostic(msgs []api.Message) string {
	var last string
	for _, m := range msgs {
		if m.Role == api.MessageRoleTool && m.ToolResult != nil && m.ToolResult.Tool == "recall" {
			preview := strings.TrimSpace(m.Content + "\n" + m.ToolResult.Content)
			if len(preview) > 150 {
				preview = preview[:150]
			}
			last = fmt.Sprintf("outcome=%q body=%q", m.ToolResult.Outcome, preview)
		}
	}
	return last
}

// resolveWorkerBriefFromUserMessages decodes the worker's outbound wire
// request and inspects ONLY role="user" messages to identify the worker's
// scoped assignment without matching filenames in shared parent context.
func resolveWorkerBriefFromUserMessages(raw []byte) (jobID, filePath, anchor string, err error) {
	var wire struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if uErr := json.Unmarshal(raw, &wire); uErr != nil {
		return "", "", "", fmt.Errorf("decode worker wire request: %w", uErr)
	}
	var userBuf strings.Builder
	for _, m := range wire.Messages {
		if m.Role != "user" {
			continue
		}
		var text string
		if uErr := json.Unmarshal(m.Content, &text); uErr != nil {
			text = string(m.Content)
		}
		userBuf.WriteString(text)
		userBuf.WriteByte('\n')
	}
	userText := userBuf.String()
	type spec struct {
		jobID, filePath, anchor string
	}
	candidates := []spec{
		{"worker_a", "worker_a.go", "WorkerAnchorA"},
		{"worker_b", "worker_b.go", "WorkerAnchorB"},
		{"worker_c", "worker_c.go", "WorkerAnchorC"},
	}
	var matched []spec
	for _, c := range candidates {
		if strings.Contains(userText, c.filePath) {
			matched = append(matched, c)
		}
	}
	if len(matched) != 1 {
		return "", "", "", fmt.Errorf("ambiguous or missing scoped worker brief in user messages (matched=%d)", len(matched))
	}
	return matched[0].jobID, matched[0].filePath, matched[0].anchor, nil
}

// verifyWorkerFanoutResults enforces independent per-job send counts and
// distinct per-job hidden payloads in deterministic sorted job order (catching
// swapped results and per-job count skew even when aggregate worker totals match).
func verifyWorkerFanoutResults(jobSends map[string]int, jobPayloads map[string]string, expectedSendsPerJob int, expectedHiddenByJob map[string]string) error {
	jobs := make([]string, 0, len(expectedHiddenByJob))
	for job := range expectedHiddenByJob {
		jobs = append(jobs, job)
	}
	slices.Sort(jobs)
	for _, job := range jobs {
		wantHidden := expectedHiddenByJob[job]
		if got := jobSends[job]; got != expectedSendsPerJob {
			return fmt.Errorf("worker job send count mismatch (%s): got %d, want %d", job, got, expectedSendsPerJob)
		}
		payload := jobPayloads[job]
		if !strings.Contains(payload, wantHidden) {
			return fmt.Errorf("swapped/mismatched payload (%s): missing %q", job, wantHidden)
		}
		for _, otherJob := range jobs {
			otherHidden := expectedHiddenByJob[otherJob]
			if otherJob != job && strings.Contains(payload, otherHidden) {
				return fmt.Errorf("swapped/mismatched payload (%s): unexpectedly contains %s's %q", job, otherJob, otherHidden)
			}
		}
	}
	return nil
}
