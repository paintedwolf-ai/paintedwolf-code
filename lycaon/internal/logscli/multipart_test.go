package logscli

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/debugretention"
	"github.com/lycaon/lycaon/internal/logview"
	"github.com/lycaon/lycaon/internal/testutil"
)

func testCaptureDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

func TestMultiPartCaptureReadWholeAndInOrderAcrossAllReaders(t *testing.T) {
	dir := t.TempDir()
	baseLLM := filepath.Join(dir, "llm-requests.jsonl")
	baseSess := filepath.Join(dir, "sessions.jsonl")
	baseLog := filepath.Join(dir, "sidecar.log")

	body1 := "FIRST_PART_TOOL_OUTPUT:" + strings.Repeat("a", 600)
	digest1 := testCaptureDigest(body1)
	argsBody := "LARGE_COMMAND_SCRIPT:" + strings.Repeat("b", 600)
	argsDigest := testCaptureDigest(argsBody)

	t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.UTC)

	// Part 1 of llm-requests.jsonl: call 1 (defines body1 and argsBody) and call 2.
	rec1 := map[string]any{
		"ts":         t0.Format(time.RFC3339),
		"call":       "stream",
		"surface":    "coordinator",
		"agent_type": "coordinator",
		"model":      "test-model",
		"session_id": "sess-1",
		"iteration":  1,
		"messages": []map[string]any{
			{"id": "u1", "role": "user", "content": "start task", "created_at": t0.Format(time.RFC3339)},
			{
				"id": "a1", "role": "assistant", "content": "running check", "created_at": t0.Add(time.Second).Format(time.RFC3339),
				"tool_calls": []map[string]any{
					{"id": "tc-1", "name": "command", "args": map[string]any{"command": argsBody + "\n[capture-body " + argsDigest + "]"}},
				},
			},
			{"id": "t1", "role": "tool", "content": body1 + "\n[capture-body " + digest1 + "]", "created_at": t0.Add(2 * time.Second).Format(time.RFC3339)},
		},
	}
	// Part 2 of llm-requests.jsonl: call 3 references body1 and argsBody from part 1!
	rec2 := map[string]any{
		"ts":         t0.Add(10 * time.Second).Format(time.RFC3339),
		"call":       "stream",
		"surface":    "coordinator",
		"agent_type": "coordinator",
		"model":      "test-model",
		"session_id": "sess-1",
		"iteration":  2,
		"messages": []map[string]any{
			{"id": "u1", "role": "user", "content": "start task", "created_at": t0.Format(time.RFC3339)},
			{
				"id": "a1", "role": "assistant", "content": "running check", "created_at": t0.Add(time.Second).Format(time.RFC3339),
				"tool_calls": []map[string]any{
					{"id": "tc-1", "name": "command", "args": map[string]any{"command": fmt.Sprintf("[capture-body %s — identical to its first appearance in part 1]", argsDigest)}},
				},
			},
			{"id": "t1", "role": "tool", "content": fmt.Sprintf("[capture-body %s — identical to its first appearance in part 1]", digest1), "created_at": t0.Add(2 * time.Second).Format(time.RFC3339)},
			{"id": "a2", "role": "assistant", "content": "all done in part 2", "created_at": t0.Add(11 * time.Second).Format(time.RFC3339)},
		},
	}
	// Part 3 of llm-requests.jsonl: call 4.
	rec3 := map[string]any{
		"ts":         t0.Add(20 * time.Second).Format(time.RFC3339),
		"call":       "stream",
		"surface":    "coordinator",
		"agent_type": "coordinator",
		"model":      "test-model",
		"session_id": "sess-1",
		"iteration":  3,
		"messages": []map[string]any{
			{"id": "a3", "role": "assistant", "content": "final part 3", "created_at": t0.Add(21 * time.Second).Format(time.RFC3339)},
		},
	}

	writeJSONLine := func(path string, v any) {
		raw, err := json.Marshal(v)
		testutil.FailErr(t, "marshal", err)
		testutil.FailErr(t, "write", os.WriteFile(path, append(raw, '\n'), 0o600))
	}
	writeJSONLine(debugretention.PartPath(baseLLM, 1), rec1)
	writeJSONLine(debugretention.PartPath(baseLLM, 2), rec2)
	writeJSONLine(debugretention.PartPath(baseLLM, 3), rec3)

	writeJSONLine(baseSess, map[string]any{
		"ts": t0.Format(time.RFC3339), "session_id": "sess-1", "agent_type": "coordinator", "task": "start task",
	})
	testutil.FailErr(t, "write log part 1", os.WriteFile(debugretention.PartPath(baseLog, 1), []byte("time=2027-01-02T10:00:00Z level=INFO msg=\"part1\"\n"), 0o600))
	testutil.FailErr(t, "write log part 2", os.WriteFile(debugretention.PartPath(baseLog, 2), []byte("time=2027-01-02T10:00:10Z level=WARN msg=\"part2\"\n"), 0o600))

	// 1. logview.Capture reads all parts in order.
	capt, err := logview.Resolve(dir)
	testutil.FailErr(t, "resolve", err)

	llmRecs, err := capt.LLM()
	testutil.FailErr(t, "capt.LLM", err)
	if len(llmRecs) != 3 {
		t.Fatalf("capt.LLM() = %d records, want 3", len(llmRecs))
	}
	if llmRecs[0].Iteration != 1 || llmRecs[1].Iteration != 2 || llmRecs[2].Iteration != 3 {
		t.Fatalf("LLM order = [%d, %d, %d], want [1, 2, 3]", llmRecs[0].Iteration, llmRecs[1].Iteration, llmRecs[2].Iteration)
	}

	logRecs, err := capt.LogRecords()
	testutil.FailErr(t, "capt.LogRecords", err)
	if len(logRecs) != 2 || logRecs[0].Msg != "part1" || logRecs[1].Msg != "part2" {
		t.Fatalf("LogRecords = %+v, want part1 then part2", logRecs)
	}

	// 2. SelectCall resolves cross-part body references (both content and tool_calls.args).
	call2, idx, err := logview.SelectCall(llmRecs, 2)
	testutil.FailErr(t, "SelectCall(2)", err)
	if idx != 2 {
		t.Fatalf("SelectCall index = %d, want 2", idx)
	}
	if !strings.Contains(string(call2.Messages[2].Content), body1) {
		t.Fatalf("SelectCall(2) tool content did not resolve cross-part ref: %s", string(call2.Messages[2].Content))
	}
	if !strings.Contains(string(call2.Messages[1].ToolCalls[0].Args), argsBody) {
		t.Fatalf("SelectCall(2) tool args did not resolve cross-part ref: %s", string(call2.Messages[1].ToolCalls[0].Args))
	}

	// 3. logscli commands (`llm`, `prompt`, `timeline`, `session`, `tools`, `overview`, `--file`) read all parts in order.
	for _, args := range [][]string{
		{"llm", "--dir", dir, "--no-color"},
		{"llm", "--file", baseLLM, "--no-color"},
		{"prompt", "2", "--dir", dir, "--no-color"},
		{"timeline", "--dir", dir, "--no-color"},
		{"session", "--dir", dir, "--no-color"},
		{"tools", "--dir", dir, "--no-color"},
		{"overview", "--dir", dir, "--no-color"},
	} {
		var buf bytes.Buffer
		err := runWithFollowHooks(&buf, followHooks{waitIdle: func() bool { return false }}, "pw-logs", args)
		testutil.FailErr(t, "logscli "+strings.Join(args, " "), err)
		out := buf.String()
		if args[0] == "prompt" {
			if !strings.Contains(out, body1) || !strings.Contains(out, argsBody) {
				t.Fatalf("prompt 2 missing resolved cross-part bodies:\n%s", out)
			}
		}
		if args[0] == "timeline" {
			if !strings.Contains(out, "all done in part 2") || !strings.Contains(out, "final part 3") {
				t.Fatalf("timeline missing later parts:\n%s", out)
			}
		}
	}

	// 4. Tailer follows across all 3 parts in order without resetting.
	tail := logview.NewTailer[logview.LLMRecord](baseLLM, true)
	recs, reset, err := tail.PollReset()
	testutil.FailErr(t, "PollReset", err)
	if reset {
		t.Fatal("expected multi-part continuation not to report reset")
	}
	if len(recs) != 3 || recs[0].Iteration != 1 || recs[2].Iteration != 3 {
		t.Fatalf("Tailer PollReset got %d recs, want 3 in order", len(recs))
	}

	// 5. Removing part 1 leaves part 2 & 3 readable, and unresolved refs explicitly state what is missing.
	testutil.FailErr(t, "remove part 1", os.Remove(debugretention.PartPath(baseLLM, 1)))

	captAfter, err := logview.Resolve(dir)
	testutil.FailErr(t, "resolve after removing part 1", err)
	remaining, err := captAfter.LLM()
	testutil.FailErr(t, "captAfter.LLM", err)
	if len(remaining) != 2 || remaining[0].Iteration != 2 || remaining[1].Iteration != 3 {
		t.Fatalf("remaining LLM records = %d, want 2 (iterations 2, 3)", len(remaining))
	}

	var promptOut bytes.Buffer
	err = runWithFollowHooks(&promptOut, followHooks{waitIdle: func() bool { return false }}, "pw-logs", []string{"prompt", "1", "--dir", dir, "--no-color"})
	testutil.FailErr(t, "prompt after removing part 1", err)
	if !strings.Contains(promptOut.String(), "missing") || !strings.Contains(promptOut.String(), "part 1") || !strings.Contains(promptOut.String(), digest1) {
		t.Fatalf("prompt with missing part 1 should say what is missing, got:\n%s", promptOut.String())
	}

	var timelineOut bytes.Buffer
	err = runWithFollowHooks(&timelineOut, followHooks{waitIdle: func() bool { return false }}, "pw-logs", []string{"timeline", "--dir", dir, "--no-color"})
	testutil.FailErr(t, "timeline after removing part 1", err)
	if !strings.Contains(timelineOut.String(), "all done in part 2") || !strings.Contains(timelineOut.String(), "final part 3") {
		t.Fatalf("timeline after removing part 1 missing records:\n%s", timelineOut.String())
	}
}
