package promptcache

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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

func waitForAssistantText(t *testing.T, ctx context.Context, h *wiring.Harness, sessID, substr string, timeout time.Duration) []api.Message {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msgs, err := h.Store.Transcript.GetMessages(ctx, sessID)
		testutil.FailErr(t, "get transcript", err)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, substr) {
				return msgs
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	msgs, _ := h.Store.Transcript.GetMessages(ctx, sessID)
	t.Fatalf("timed out waiting for assistant text %q in session %s (messages=%d)", substr, sessID, len(msgs))
	return nil
}

// submitPromptWithProgressWatchdog runs a blocking Submissions.Prompt under a
// cancellable child context while monitoring live wire-call progress. If no new
// progress occurs for stallLimit, it cancels the child context, waits for clean
// Prompt teardown, and fails the test with a no-progress diagnostic.
func submitPromptWithProgressWatchdog(
	t *testing.T,
	parentCtx context.Context,
	h *wiring.Harness,
	sessID, prompt string,
	stallLimit time.Duration,
	progressFn func() int,
) {
	t.Helper()
	runCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	start := time.Now()
	done := make(chan struct{})
	var stallMu sync.Mutex
	stalled := false
	stallProgress := 0
	var stalledFor time.Duration

	var wg sync.WaitGroup
	if progressFn != nil && stallLimit > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ticker := time.NewTicker(100 * time.Millisecond)
			defer ticker.Stop()
			lastProgress := progressFn()
			lastProgressAt := time.Now()
			for {
				select {
				case <-done:
					return
				case <-parentCtx.Done():
					return
				case <-ticker.C:
					cur := progressFn()
					if cur != lastProgress {
						lastProgress = cur
						lastProgressAt = time.Now()
					} else if elapsed := time.Since(lastProgressAt); elapsed > stallLimit {
						stallMu.Lock()
						stalled = true
						stallProgress = cur
						stalledFor = elapsed
						stallMu.Unlock()
						cancel()
						return
					}
				}
			}
		}()
	}

	_, err := h.Sessions.Manager.Submissions.Prompt(runCtx, sessID, prompt)
	close(done)
	wg.Wait()

	stallMu.Lock()
	wasStalled := stalled
	curProg := stallProgress
	stallDur := stalledFor
	stallMu.Unlock()
	if wasStalled {
		t.Fatalf("no-progress stall during Submissions.Prompt in session %s: progress=%d stalled_for=%s elapsed=%s prompt_err=%v",
			sessID, curProg, stallDur.Round(time.Millisecond), time.Since(start).Round(time.Millisecond), err)
	}
	testutil.FailErr(t, "submit prompt", err)
}

func waitForAssistantTextWithProgress(
	t *testing.T,
	ctx context.Context,
	h *wiring.Harness,
	sessID, substr string,
	maxTotal, stallLimit time.Duration,
	progressFn func() int,
) []api.Message {
	t.Helper()
	start := time.Now()
	deadline := start.Add(maxTotal)
	lastProgress := -1
	lastProgressAt := start
	for time.Now().Before(deadline) {
		msgs, err := h.Store.Transcript.GetMessages(ctx, sessID)
		testutil.FailErr(t, "get transcript", err)
		for _, m := range msgs {
			if m.Role == api.MessageRoleAssistant && strings.Contains(m.Content, substr) {
				return msgs
			}
		}
		if progressFn != nil {
			cur := progressFn()
			if cur != lastProgress {
				lastProgress = cur
				lastProgressAt = time.Now()
			} else if stallLimit > 0 && time.Since(lastProgressAt) > stallLimit {
				t.Fatalf("no-progress stall waiting for %q in session %s: progress=%d stalled_for=%s elapsed=%s messages=%d lastRecall={%s}",
					substr, sessID, cur, time.Since(lastProgressAt).Round(time.Millisecond),
					time.Since(start).Round(time.Millisecond), len(msgs), lastRecallDiagnostic(msgs))
			}
		}
		time.Sleep(40 * time.Millisecond)
	}
	msgs, _ := h.Store.Transcript.GetMessages(ctx, sessID)
	cur := -1
	if progressFn != nil {
		cur = progressFn()
	}
	t.Fatalf("timed out waiting for assistant text %q in session %s (progress=%d elapsed=%s messages=%d)",
		substr, sessID, cur, time.Since(start).Round(time.Millisecond), len(msgs))
	return nil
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
