package logview

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func TestCollectProblems(t *testing.T) {
	sessions := []SessionRecord{
		{SessionID: "c", AgentType: "coordinator", Task: "do"},
		{SessionID: "w", ParentSessionID: "c", AgentType: "command-verifier", Task: "scope"},
	}
	llm := []LLMRecord{
		{SessionID: "c", AgentType: "coordinator", Iteration: 1, Messages: []LLMMessage{
			{Role: "user", Content: rawStr(t, "Rejected: nope\nCode: WRITE_SCOPE_DENIED")},
		}},
		{SessionID: "w", AgentType: "command-verifier", Iteration: 1, Messages: []LLMMessage{
			{Role: "user", Content: rawStr(t, "start")},
			{Role: "assistant", Content: rawStr(t, "run"), ToolCalls: []LLMToolCall{
				{Name: "command", Args: json.RawMessage(`{"cmd":"x"}`)},
			}},
			{Role: "tool", Content: rawStr(t, `{"ExitCode":1,"out":"boom"}`)},
		}},
		{SessionID: "w", AgentType: "command-verifier", Iteration: 2, Messages: []LLMMessage{
			{Role: "user", Content: rawStr(t, "[host:worker-closeout]\nfinal")},
		}},
	}
	httpRecs := []HTTPRecord{{Method: "POST", Path: "/x", Status: 500}}
	denPerf := []DenPerfRecord{{
		Event:  "loop-stall",
		Detail: map[string]any{"lag_ms": float64(748), "recent": "thumbnail.capture:start"},
	}}

	got := CollectProblems(BuildSessionTree(sessions, llm), httpRecs, denPerf)
	kinds := map[ProblemKind]int{}
	for _, p := range got {
		kinds[p.Kind]++
	}
	for _, k := range []ProblemKind{ProblemWorker, ProblemRejection, ProblemToolError, ProblemHTTP, ProblemStall} {
		if kinds[k] == 0 {
			t.Errorf("expected a problem of kind %d, got none (all: %+v)", k, got)
		}
	}
}

func TestToolExitFailure(t *testing.T) {
	if _, bad := toolExitFailure(`{"ExitCode":0}`); bad {
		t.Error("exit 0 is not a failure")
	}
	if code, bad := toolExitFailure(`{"ExitCode":2,"x":1}`); !bad || code != "2" {
		t.Errorf("exit 2 → code=%q bad=%v", code, bad)
	}
	if _, bad := toolExitFailure(`{"available":false}`); bad {
		t.Error("git unavailable is benign, not a failure")
	}
}

func TestRenderProblemsEmpty(t *testing.T) {
	var buf bytes.Buffer
	if err := testDisplay().RenderProblems(&buf, nil); err != nil {
		testutil.FailErr(t, "testDisplay failed", err)
	}
	if !strings.Contains(buf.String(), "no problems") {
		t.Errorf("empty render = %q", buf.String())
	}
}

func TestToolExitFailureReadsStoredCommandResults(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "llm-requests.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	intPtr := func(v int) *int { return &v }
	shortRes := &hostcmd.Result{
		Stages:   []hostcmd.StageResult{{Command: "false", ExitCode: intPtr(2)}},
		ExitCode: 2,
		Tail:     "boom",
		OK:       false,
	}
	longRes := &hostcmd.Result{
		Stages:   []hostcmd.StageResult{{Command: "make test", ExitCode: intPtr(7)}},
		ExitCode: 7,
		Tail:     strings.Repeat("failing output line\n", 40),
		OK:       false,
	}
	okRes := &hostcmd.Result{
		Stages:   []hostcmd.StageResult{{Command: "true", ExitCode: intPtr(0)}},
		ExitCode: 0,
		Tail:     strings.Repeat("ok line\n", 80),
		OK:       true,
	}
	shortRaw, err := literaljson.Marshal(shortRes)
	testutil.FailErr(t, "marshal short result", err)
	longRaw, err := literaljson.Marshal(longRes)
	testutil.FailErr(t, "marshal long result", err)
	okRaw, err := literaljson.Marshal(okRes)
	testutil.FailErr(t, "marshal ok result", err)

	observability.LogLLMRequest("mock", "mock", "complete", []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "run"},
		{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "c1", Name: "command", Args: map[string]any{"command": "false"}},
			{ID: "c2", Name: "command", Args: map[string]any{"command": "make test"}},
			{ID: "c3", Name: "command", Args: map[string]any{"command": "true"}},
		}},
		{ID: "t1", Role: api.MessageRoleTool, Content: string(shortRaw)},
		{ID: "t2", Role: api.MessageRoleTool, Content: string(longRaw)},
		{ID: "t3", Role: api.MessageRoleTool, Content: string(okRaw)},
	}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
		SessionID: "w", AgentType: "command-verifier", Iteration: 1,
	}, nil, "")

	f, err := os.Open(logPath)
	testutil.FailErr(t, "open captured llm-requests.jsonl", err)
	defer func() { _ = f.Close() }()
	llmRecs, err := ReadJSONL[LLMRecord](f)
	testutil.FailErr(t, "read captured llm-requests.jsonl", err)
	if len(llmRecs) != 1 {
		t.Fatalf("captured llm records = %d, want 1", len(llmRecs))
	}
	longStored := messageText(llmRecs[0].Messages[3].Content)
	if !strings.Contains(longStored, "[capture-body ") {
		t.Fatalf("expected long stored result to carry capture-body marker, got %d bytes", len(longStored))
	}

	sessions := []SessionRecord{{SessionID: "w", AgentType: "command-verifier", Task: "verify"}}
	problems := CollectProblems(BuildSessionTree(sessions, llmRecs), nil, nil)
	var toolErrs []string
	for _, p := range problems {
		if p.Kind == ProblemToolError {
			toolErrs = append(toolErrs, p.Summary)
		}
	}
	if len(toolErrs) != 2 || !strings.Contains(toolErrs[0], "exit 2") || !strings.Contains(toolErrs[1], "exit 7") {
		t.Fatalf("tool error problems = %v, want exit 2 and exit 7", toolErrs)
	}

	// A shortened/truncated JSON result still exposes its top-level exit_code.
	shortened := observability.TruncateDebugContent(string(longRaw), 140)
	if code, bad := toolExitFailure(shortened); !bad || code != "7" {
		t.Fatalf("shortened result -> code=%q bad=%v (input=%q)", code, bad, shortened)
	}
	if _, bad := toolExitFailure(`{"stdout":"\"exit_code\":2"}`); bad {
		t.Fatal("nested string mentioning exit_code must not be treated as a failure")
	}
}

func TestCollectProblemsHidesOnly404ForPendingSession(t *testing.T) {
	httpRecs := []HTTPRecord{
		{Method: "GET", Path: "/api/sessions/__session_create_pending__/events", Status: 404},
		{Method: "GET", Path: "/api/sessions/__session_create_pending__/events", Status: 500},
	}
	got := CollectProblems(nil, httpRecs, nil)
	if len(got) != 1 || !strings.Contains(got[0].Summary, "500") {
		t.Fatalf("problems = %+v, want only the 500 error", got)
	}
}

func TestConfigSetFieldDoesNotMutateOnValidationError(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.SetField("color", "bogus"); err == nil {
		t.Fatal("expected validation error for bogus color")
	}
	if cfg.Color != "auto" {
		t.Fatalf("cfg.Color mutated to %q after validation error, want %q", cfg.Color, "auto")
	}
}

func TestRepeatedLongCommandFailureNotShownAsSuccess(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "llm-requests.jsonl")
	t.Setenv("LYCAON_LLM_DEBUG", "1")
	t.Setenv("LYCAON_LLM_DEBUG_FILE", logPath)
	observability.CloseLLMDebug()
	t.Cleanup(observability.CloseLLMDebug)

	intPtr := func(v int) *int { return &v }
	longFail := &hostcmd.Result{
		Stages:   []hostcmd.StageResult{{Command: "make test", ExitCode: intPtr(7)}},
		ExitCode: 7,
		Tail:     strings.Repeat("failing output line\n", 40),
		OK:       false,
	}
	longRaw, err := literaljson.Marshal(longFail)
	testutil.FailErr(t, "marshal long failing result", err)

	observability.LogLLMRequest("mock", "mock", "complete", []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "run"},
		{ID: "a1", Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{
			{ID: "c1", Name: "command", Args: map[string]any{"command": "make test"}},
			{ID: "c2", Name: "command", Args: map[string]any{"command": "make test"}},
		}},
		{ID: "t1", Role: api.MessageRoleTool, Content: string(longRaw)},
		{ID: "t2", Role: api.MessageRoleTool, Content: string(longRaw)},
	}, nil, observability.LLMRequestTiming{}, observability.LLMUsageCapture{}, observability.LLMRequestDebug{
		SessionID: "w", AgentType: "command-verifier", Iteration: 1,
	}, nil, "")

	f, err := os.Open(logPath)
	testutil.FailErr(t, "open captured llm-requests.jsonl", err)
	defer func() { _ = f.Close() }()
	llmRecs, err := ReadJSONL[LLMRecord](f)
	testutil.FailErr(t, "read captured llm-requests.jsonl", err)
	secondStored := messageText(llmRecs[0].Messages[3].Content)
	if !strings.Contains(secondStored, "identical to its first appearance") {
		t.Fatalf("expected second identical long result to be stored as a reference, got %q", secondStored)
	}

	sessions := []SessionRecord{{SessionID: "w", AgentType: "command-verifier", Task: "verify"}}
	problems := CollectProblems(BuildSessionTree(sessions, llmRecs), nil, nil)
	var toolErrs []string
	for _, p := range problems {
		if p.Kind == ProblemToolError {
			toolErrs = append(toolErrs, p.Summary)
		}
	}
	if len(toolErrs) != 2 {
		t.Fatalf("tool error problems = %v, want 2 (both original and repeated failure)", toolErrs)
	}

	events := BuildEventLog(sessions, llmRecs, nil)
	var cmdEvents []Event
	for _, ev := range events {
		if ev.Kind == EventTool && ev.Tool == "command" {
			cmdEvents = append(cmdEvents, ev)
		}
	}
	if len(cmdEvents) != 2 {
		t.Fatalf("command events = %+v, want 2", cmdEvents)
	}
	for i, ev := range cmdEvents {
		if !ev.Err || !strings.Contains(ev.Summary, "exit 7") || strings.Contains(ev.Summary, "exit 0") {
			t.Fatalf("command event %d = %+v, want Err=true with exit 7 (never exit 0)", i, ev)
		}
	}

	// Even an unresolved capture-body reference must not fabricate exit 0.
	summary, _ := toolSummary("command", json.RawMessage(`{"command":"make test"}`), secondStored)
	if strings.Contains(summary, "exit 0") {
		t.Fatalf("unresolved capture-body reference fabricated exit 0: %q", summary)
	}
}
