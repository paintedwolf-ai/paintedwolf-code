package messageview

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPythonLongInlineScriptKeepsTitleAcrossRunningSettledReopen(t *testing.T) {
	t.Parallel()

	longCode := strings.Repeat("x = 1\n", 900) // > 4096 bytes
	args := map[string]any{
		"code":    longCode,
		"purpose": "Generate quarterly PDF",
		"cwd":     "@repo",
		"args":    []any{"--strict"},
	}

	assistantMsg := api.Message{
		ID:   "m-asst",
		Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{
			ID:   "call-py-long",
			Name: "python",
			Args: args,
		}},
	}
	zero := 0
	resultMsg := api.Message{
		ID:   "m-res",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID: "call-py-long",
			Tool:       "python",
			ToolArgs:   args,
			Content:    `{"exit_code":0}`,
			CardFacts:  []api.ActionFact{{Kind: api.ActionFactResult, Outcome: "passed", ExitCode: &zero}},
		},
	}

	// Running view (assistant tool call).
	running := TranscriptMessage(assistantMsg)
	call := running.ToolCalls[0]
	if call.ArgsRef == nil {
		t.Fatal("expected ArgsRef for oversized python arguments")
	}
	if call.Action == nil || call.Action.Label != "Generate quarterly PDF" {
		t.Fatalf("running action label = %+v, want %q", call.Action, "Generate quarterly PDF")
	}
	if _, hasCode := call.Args["code"]; hasCode {
		t.Fatal("preview should drop oversized code")
	}
	if call.Args["purpose"] != "Generate quarterly PDF" {
		t.Fatalf("preview lost purpose: %+v", call.Args)
	}

	// Retained content still points to the full input.
	retained, _, err := RetainedContent(assistantMsg, "tool_args", "call-py-long")
	if err != nil || !strings.Contains(retained, "x = 1") {
		t.Fatalf("RetainedContent(call) = (len=%d, err=%v), want full code", len(retained), err)
	}

	// Settled view (tool result) through both single-message and context projection.
	settledSingle := TranscriptMessage(resultMsg)
	settledWithCtx := TranscriptMessagesWithContext([]api.Message{assistantMsg, resultMsg}, nil, nil)[1]
	for label, settled := range map[string]api.Message{"single": settledSingle, "context": settledWithCtx} {
		res := settled.ToolResult
		if res.ToolArgsRef == nil {
			t.Fatalf("%s: expected ToolArgsRef for oversized python arguments", label)
		}
		if res.Action == nil || res.Action.Label != "Generate quarterly PDF" {
			t.Fatalf("%s: settled action label = %+v, want %q", label, res.Action, "Generate quarterly PDF")
		}
		if _, hasCode := res.ToolArgs["code"]; hasCode {
			t.Fatalf("%s: result preview should drop oversized code", label)
		}
		if res.ToolArgs["purpose"] != "Generate quarterly PDF" {
			t.Fatalf("%s: result preview lost purpose: %+v", label, res.ToolArgs)
		}
	}
}

func TestPythonRedactedPurposeFallsBackInTranscript(t *testing.T) {
	t.Parallel()

	assistantMsg := api.Message{
		ID:   "m-asst-redacted",
		Role: api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{
			ID:   "call-py-red",
			Name: "python",
			Args: map[string]any{"script": "sync.py", "purpose": "Sync with [REDACTED]"},
		}},
		HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
			Field:  "tool_calls.0.args.purpose",
			Start:  10,
			Length: 10,
			Kind:   api.RedactionKindSecret,
		}}),
	}
	resultMsg := api.Message{
		ID:   "m-res-redacted",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID: "call-py-red",
			Tool:       "python",
			ToolArgs:   map[string]any{"script": "sync.py", "purpose": "Sync with {{paintedwolf-secret:abc}}"},
			Content:    `{"exit_code":0}`,
		},
		HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
			Field:  "tool_result.tool_args.purpose",
			Start:  10,
			Length: 26,
			Kind:   api.RedactionKindManagedReference,
		}}),
	}

	callProj := TranscriptMessage(assistantMsg)
	if got := callProj.ToolCalls[0].Action.Label; got != "Run sync.py" {
		t.Fatalf("redacted call label = %q, want %q", got, "Run sync.py")
	}
	resProj := TranscriptMessage(resultMsg)
	if got := resProj.ToolResult.Action.Label; got != "Run sync.py" {
		t.Fatalf("redacted result label = %q, want %q", got, "Run sync.py")
	}
}

func TestPythonOversizedPurposeIsBoundedAndRespectsLateRedaction(t *testing.T) {
	t.Parallel()

	t.Run("oversized unredacted purpose stays compact and agrees across running, settled, and restart", func(t *testing.T) {
		t.Parallel()
		longPurpose := "Analyze quarterly revenue trends " + strings.Repeat("details ", 700) // > 4096 bytes
		args := map[string]any{
			"code":    "print(1)",
			"purpose": longPurpose,
		}
		asst := api.Message{
			ID:        "m-asst-big-purpose",
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "call-big-p", Name: "python", Args: args}},
		}
		res := api.Message{
			ID:   "m-res-big-purpose",
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				ToolCallID: "call-big-p",
				Tool:       "python",
				ToolArgs:   args,
				Content:    `{"exit_code":0}`,
			},
		}

		running := TranscriptMessage(asst)
		call := running.ToolCalls[0]
		if call.ArgsRef == nil {
			t.Fatal("expected ArgsRef for oversized purpose")
		}
		previewBytes, err := json.Marshal(call.Args)
		if err != nil {
			t.Fatalf("marshal preview: %v", err)
		}
		if len(previewBytes) > InlineArgumentsBytes {
			t.Fatalf("preview exceeded InlineArgumentsBytes: %d > %d", len(previewBytes), InlineArgumentsBytes)
		}
		wantTitle := call.Action.Label
		if wantTitle == "" || wantTitle == "Run Python" {
			t.Fatalf("expected bounded purpose title, got %q", wantTitle)
		}

		settled := TranscriptMessage(res)
		projectedWithCtx := TranscriptMessagesWithContext([]api.Message{asst, res}, nil, nil)[1]
		if settled.ToolResult.Action.Label != wantTitle || projectedWithCtx.ToolResult.Action.Label != wantTitle {
			t.Fatalf("title mismatch across projection: running=%q settled=%q context=%q",
				wantTitle, settled.ToolResult.Action.Label, projectedWithCtx.ToolResult.Action.Label)
		}
		retained, _, err := RetainedContent(asst, "tool_args", "call-big-p")
		if err != nil || len(retained) <= InlineArgumentsBytes {
			t.Fatalf("RetainedContent lost full oversized purpose: len=%d err=%v", len(retained), err)
		}
	})

	t.Run("oversized purpose with late redaction falls back rather than showing unredacted prefix", func(t *testing.T) {
		t.Parallel()
		lateRedacted := "Process invoices " + strings.Repeat("x", 5000) + " " + secretmatch.RedactedMarker
		args := map[string]any{
			"script":  "invoices.py",
			"purpose": lateRedacted,
		}
		asst := api.Message{
			ID:        "m-asst-late-red",
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "call-late-red", Name: "python", Args: args}},
		}
		res := api.Message{
			ID:   "m-res-late-red",
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				ToolCallID: "call-late-red",
				Tool:       "python",
				ToolArgs:   args,
				Content:    `{"exit_code":0}`,
			},
			HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
				Field:  "tool_result.tool_args.purpose",
				Start:  5018,
				Length: len([]rune(secretmatch.RedactedMarker)),
				Kind:   api.RedactionKindSecret,
			}}),
		}

		running := TranscriptMessage(asst)
		if got := running.ToolCalls[0].Action.Label; got != "Run invoices.py" {
			t.Fatalf("running label with late redaction = %q, want %q", got, "Run invoices.py")
		}
		if _, kept := running.ToolCalls[0].Args["purpose"]; kept {
			t.Fatal("redacted oversized purpose must not be kept in inline preview")
		}

		settled := TranscriptMessage(res)
		if got := settled.ToolResult.Action.Label; got != "Run invoices.py" {
			t.Fatalf("settled label with late redaction = %q, want %q", got, "Run invoices.py")
		}
	})

	t.Run("single grapheme cluster with thousands of combining marks falls back and stays within InlineArgumentsBytes", func(t *testing.T) {
		t.Parallel()
		zalgo := "a" + strings.Repeat("\u0301", 5000) // 1 grapheme cluster, > 10 KB
		args := map[string]any{
			"code":    "print(1)",
			"purpose": zalgo,
		}
		asst := api.Message{
			ID:        "m-asst-zalgo",
			Role:      api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{{ID: "call-zalgo", Name: "python", Args: args}},
		}
		res := api.Message{
			ID:   "m-res-zalgo",
			Role: api.MessageRoleTool,
			ToolResult: &api.ToolResult{
				ToolCallID: "call-zalgo",
				Tool:       "python",
				ToolArgs:   args,
				Content:    `{"exit_code":0}`,
			},
		}

		running := TranscriptMessage(asst)
		call := running.ToolCalls[0]
		if call.ArgsRef == nil {
			t.Fatal("expected ArgsRef for oversized combining-mark purpose")
		}
		if call.Action.Label != "Run Python" {
			t.Fatalf("zalgo purpose running label = %q, want %q", call.Action.Label, "Run Python")
		}
		if _, kept := call.Args["purpose"]; kept {
			t.Fatal("oversized single-cluster purpose must not be kept in inline preview")
		}
		previewBytes, err := json.Marshal(call.Args)
		if err != nil {
			t.Fatalf("marshal preview: %v", err)
		}
		if len(previewBytes) > InlineArgumentsBytes {
			t.Fatalf("preview exceeded InlineArgumentsBytes: %d > %d", len(previewBytes), InlineArgumentsBytes)
		}

		settled := TranscriptMessage(res)
		if settled.ToolResult.Action.Label != "Run Python" {
			t.Fatalf("zalgo purpose settled label = %q, want %q", settled.ToolResult.Action.Label, "Run Python")
		}
		retained, _, err := RetainedContent(asst, "tool_args", "call-zalgo")
		if err != nil || len(retained) <= InlineArgumentsBytes {
			t.Fatalf("RetainedContent lost original arguments: len=%d err=%v", len(retained), err)
		}
	})
}
