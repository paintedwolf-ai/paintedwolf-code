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
	if call.Action.Ran.Text != "x = 1" {
		t.Fatalf("running action ran = %q, want bounded first line %q", call.Action.Ran.Text, "x = 1")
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

	// Settled view (tool result) and reopened projection.
	for _, pass := range []string{"settled", "reopened"} {
		settled := TranscriptMessage(resultMsg)
		res := settled.ToolResult
		if res.ToolArgsRef == nil {
			t.Fatalf("%s: expected ToolArgsRef for oversized python arguments", pass)
		}
		if res.Action == nil || res.Action.Label != "Generate quarterly PDF" {
			t.Fatalf("%s: settled action label = %+v, want %q", pass, res.Action, "Generate quarterly PDF")
		}
		if res.Action.Ran.Text != "x = 1" {
			t.Fatalf("%s: settled action ran = %q, want bounded first line %q", pass, res.Action.Ran.Text, "x = 1")
		}
		if _, hasCode := res.ToolArgs["code"]; hasCode {
			t.Fatalf("%s: result preview should drop oversized code", pass)
		}
		if res.ToolArgs["purpose"] != "Generate quarterly PDF" {
			t.Fatalf("%s: result preview lost purpose: %+v", pass, res.ToolArgs)
		}
	}

	// Long single-line code is bounded identically on running, settled, and reopened messages.
	longSingleLine := "print('" + strings.Repeat("a", 5000) + "')"
	singleArgs := map[string]any{"code": longSingleLine, "purpose": "Single line run"}
	singleAsst := api.Message{
		ID:        "m-asst-single",
		Role:      api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-py-single", Name: "python", Args: singleArgs}},
	}
	singleRes := api.Message{
		ID:   "m-res-single",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID: "call-py-single",
			Tool:       "python",
			ToolArgs:   singleArgs,
			Content:    `{"exit_code":0}`,
		},
	}
	singleRunning := TranscriptMessage(singleAsst).ToolCalls[0]
	if singleRunning.ArgsRef == nil {
		t.Fatal("expected ArgsRef for long single-line python code")
	}
	if _, hasCode := singleRunning.Args["code"]; hasCode {
		t.Fatal("single-line preview should drop oversized code")
	}
	if singleRunning.Action == nil || len([]rune(singleRunning.Action.Ran.Text)) > 96 || !strings.HasPrefix(singleRunning.Action.Ran.Text, "print('aaa") {
		t.Fatalf("running single-line action ran = %+v, want bounded prefix (<= 96 runes)", singleRunning.Action)
	}
	singleRetained, _, err := RetainedContent(singleAsst, "tool_args", "call-py-single")
	if err != nil || len(singleRetained) <= InlineArgumentsBytes {
		t.Fatalf("RetainedContent(single-line) = (len=%d, err=%v), want full code", len(singleRetained), err)
	}
	for _, pass := range []string{"settled", "reopened"} {
		proj := TranscriptMessage(singleRes).ToolResult
		if proj.ToolArgsRef == nil {
			t.Fatalf("%s: expected ToolArgsRef for long single-line python code", pass)
		}
		if proj.Action == nil || proj.Action.Ran.Text != singleRunning.Action.Ran.Text {
			t.Fatalf("%s: single-line action ran = %+v, want %q", pass, proj.Action, singleRunning.Action.Ran.Text)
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
		reopened := TranscriptMessage(res)
		if settled.ToolResult.Action.Label != wantTitle || reopened.ToolResult.Action.Label != wantTitle {
			t.Fatalf("title mismatch across lifecycle: running=%q settled=%q reopened=%q",
				wantTitle, settled.ToolResult.Action.Label, reopened.ToolResult.Action.Label)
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

func TestCommandPythonOversizedInputRedactionAndReopen(t *testing.T) {
	t.Parallel()

	longStage := "python3 -c '" + strings.Repeat("x = 1; ", 700) + "print(1)'"
	tailStage := "python3 report.py"
	longCmd := longStage + " && " + tailStage
	tailStart := len(longStage) + len(" && ")
	args := map[string]any{
		"command": longCmd,
		"cwd":     "@repo",
	}
	asst := api.Message{
		ID:        "m-asst-cmd-py",
		Role:      api.MessageRoleAssistant,
		ToolCalls: []api.ToolCall{{ID: "call-cmd-py", Name: "command", Args: args}},
	}
	zero := 0
	activities := []api.CommandActivity{
		{
			ID:           "act-py-1",
			Subject:      "Prepare dataset",
			State:        "completed",
			StatusCode:   &zero,
			ExecutionIDs: []string{"exec-py-1"},
			Spans:        []api.CommandActivitySpan{{SourceRef: "src-py", StartByte: 0, EndByte: len(longStage)}},
		},
		{
			ID:           "act-py-2",
			Subject:      "Generate report",
			State:        "completed",
			StatusCode:   &zero,
			ExecutionIDs: []string{"exec-py-2"},
			Spans:        []api.CommandActivitySpan{{SourceRef: "src-py", StartByte: tailStart, EndByte: len(longCmd)}},
		},
	}
	res := api.Message{
		ID:   "m-res-cmd-py",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID: "call-cmd-py",
			Tool:       "command",
			ToolArgs:   args,
			Content:    "1\n",
			CommandProgram: &api.CommandProgramReceipt{
				ID:         "prog-py",
				SourceRef:  "src-py",
				Activities: activities,
			},
		},
	}

	running := TranscriptMessage(asst)
	if running.ToolCalls[0].ArgsRef == nil {
		t.Fatal("expected ArgsRef for oversized command python arguments")
	}
	if _, kept := running.ToolCalls[0].Args["command"]; kept {
		t.Fatal("preview should drop oversized command string")
	}
	retained, _, err := RetainedContent(asst, "tool_args", "call-cmd-py")
	if err != nil || !strings.Contains(retained, "python3 -c") {
		t.Fatalf("RetainedContent(command call) = (len=%d, err=%v), want full python3 command", len(retained), err)
	}

	// Unmarked comparison: settled and reopened projections slice the second stage from source.
	for _, pass := range []string{"settled", "reopened"} {
		settled := TranscriptMessage(res)
		tr := settled.ToolResult
		if tr.ToolArgsRef == nil {
			t.Fatalf("%s: expected ToolArgsRef for oversized command python arguments", pass)
		}
		if tr.CommandProgram == nil || len(tr.CommandProgram.Activities) != 2 {
			t.Fatalf("%s: missing command activities: %+v", pass, tr.CommandProgram)
		}
		act := tr.CommandProgram.Activities[1].Action
		if act == nil || act.Status != "done" || act.Ran.Text != tailStage {
			t.Fatalf("%s: unmarked activity action = %+v, want status=done ran=%q", pass, act, tailStage)
		}
	}

	// Late redaction inside stage one's quoted argument changes the outcome: falls back to Subject.
	lateStage := "python3 -c '" + strings.Repeat("x = 1; ", 700) + `print("` + secretmatch.RedactedMarker + `")'`
	lateRedacted := lateStage + " && " + tailStage
	redactedTailStart := len(lateStage) + len(" && ")
	markStart := strings.Index(lateRedacted, secretmatch.RedactedMarker)
	redactedRes := api.Message{
		ID:   "m-res-cmd-py-redacted",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			ToolCallID: "call-cmd-py-red",
			Tool:       "command",
			ToolArgs:   map[string]any{"command": lateRedacted},
			Content:    "ok\n",
			CommandProgram: &api.CommandProgramReceipt{
				ID:        "prog-py-red",
				SourceRef: "src-py-red",
				Activities: []api.CommandActivity{
					{
						ID:           "act-py-red-1",
						Subject:      "Prepare dataset",
						State:        "completed",
						StatusCode:   &zero,
						ExecutionIDs: []string{"exec-py-red-1"},
						Spans:        []api.CommandActivitySpan{{SourceRef: "src-py-red", StartByte: 0, EndByte: len(lateStage)}},
					},
					{
						ID:           "act-py-red-2",
						Subject:      "Generate report",
						State:        "completed",
						StatusCode:   &zero,
						ExecutionIDs: []string{"exec-py-red-2"},
						Spans:        []api.CommandActivitySpan{{SourceRef: "src-py-red", StartByte: redactedTailStart, EndByte: len(lateRedacted)}},
					},
				},
			},
		},
		HostSecretRedaction: api.NewHostSecretRedactionMeta([]api.RedactedSpan{{
			Field:  "tool_result.tool_args.command",
			Start:  markStart,
			Length: len([]rune(secretmatch.RedactedMarker)),
			Kind:   api.RedactionKindSecret,
		}}),
	}
	proj := TranscriptMessage(redactedRes)
	act := proj.ToolResult.CommandProgram.Activities[1].Action
	if act == nil || act.Ran.Text != "Generate report" {
		t.Fatalf("redacted command activity ran = %+v, want fallback subject %q", act, "Generate report")
	}
	redactedRes.HostSecretRedaction = nil
	unmarkedProj := TranscriptMessage(redactedRes)
	if got := unmarkedProj.ToolResult.CommandProgram.Activities[1].Action.Ran.Text; got != tailStage {
		t.Fatalf("unmarked comparison ran = %q, want sliced %q", got, tailStage)
	}
}
