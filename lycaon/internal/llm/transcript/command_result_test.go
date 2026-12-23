package transcript

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func commandResultMessage(t *testing.T) api.Message {
	t.Helper()
	status := 2
	body, err := json.Marshal(map[string]any{"program_id": "program", "state": "rejected", "status": status, "stdout": "earlier\noutput\n", "stderr": "native\nerror\n", "stdout_ref": "output:stdout", "executed_children": 2, "completed_effects": 1, "uncertain_effects": 0, "refusal": map[string]any{"code": "COMMAND_SYNTAX_INVALID", "feedback": "Rejected: missing quote\nFix: close the string\nCode: COMMAND_SYNTAX_INVALID", "details": map[string]any{"source_line": 2}}})
	testutil.FailErr(t, "encode command result", err)
	return api.Message{ID: "message", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: string(body), ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call", Content: string(body), Outcome: api.ToolResultOutcomeCompleted, Invocation: &api.InvocationReceipt{ID: "invocation", Tool: "command", ToolCallID: "call", Invoked: true}, CommandProgram: &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "invocation", State: "rejected", StatusCode: &status, StopCode: "COMMAND_SYNTAX_INVALID"}}}
}

func TestCommandResultProjectionPreservesTextAndCanonicalHistory(t *testing.T) {
	message := commandResultMessage(t)
	before, err := json.Marshal(message)
	testutil.FailErr(t, "capture canonical result", err)
	parts := projectCommandResult(message, api.MessageTextParts(message))
	if len(parts) != 4 || !strings.Contains(parts[0].Content, "missing quote\nFix:") || !strings.Contains(parts[1].Content, `"completed_effects":1`) || strings.Contains(parts[1].Content, `"feedback"`) || !strings.Contains(parts[1].Content, `"result_message_id":"message"`) || !strings.Contains(parts[2].Content, "\nnative\nerror\n\n") || !strings.Contains(parts[3].Content, "\nearlier\noutput\n\n") {
		t.Fatalf("command text or facts changed: %+v", parts)
	}
	for _, part := range parts {
		if part.Authority != api.ContentAuthorityNone || part.Origin != api.MessageOriginTool {
			t.Fatalf("result gained instruction authority: %+v", part)
		}
	}
	once := Project([]api.Message{message})
	twice := Project(once)
	a, err := json.Marshal(once)
	testutil.FailErr(t, "encode first projection", err)
	b, err := json.Marshal(twice)
	testutil.FailErr(t, "encode second projection", err)
	after, err := json.Marshal(message)
	testutil.FailErr(t, "capture retained result", err)
	if string(a) != string(b) || string(before) != string(after) {
		t.Fatal("projection changed history or repeated its framing")
	}
}

func TestCommandResultProjectionRequiresMatchingHostReceipts(t *testing.T) {
	for _, change := range []func(*api.Message){
		func(m *api.Message) { m.ToolResult.CommandProgram = nil },
		func(m *api.Message) { m.ToolResult.Invocation = nil },
		func(m *api.Message) { m.ToolResult.Tool = "mcp_command" },
		func(m *api.Message) { m.ToolResult.ToolCallID = "other" },
		func(m *api.Message) { m.ToolResult.Invocation.Tool = "other" },
		func(m *api.Message) { m.ToolResult.Invocation.Invoked = false },
		func(m *api.Message) { m.ToolResult.CommandProgram.ParentReceiptID = "other" },
		func(m *api.Message) { m.ToolResult.CommandProgram.ID = "other" },
		func(m *api.Message) { m.ToolResult.CommandProgram.State = "completed" },
		func(m *api.Message) { m.ToolResult.CommandProgram.StopCode = "OTHER_CODE" },
		func(m *api.Message) { n := 0; m.ToolResult.CommandProgram.StatusCode = &n },
		func(m *api.Message) { m.Origin = api.MessageOriginModel },
		func(m *api.Message) { m.ID = "" },
		func(m *api.Message) { m.Content = strings.Repeat("x", maxCommandProjectionBytes+1) },
	} {
		message := commandResultMessage(t)
		change(&message)
		parts := api.MessageTextParts(message)
		got := projectCommandResult(message, parts)
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(parts)
		if string(a) != string(b) {
			t.Fatalf("unbound content was projected: %s", a)
		}
	}
}

func TestCommandProjectionPreservesLiteralAndActualNewlines(t *testing.T) {
	message := commandResultMessage(t)
	var body map[string]any
	testutil.FailErr(t, "decode fixture", json.Unmarshal([]byte(message.Content), &body))
	literal := "literal\\n and real\nline"
	body["stdout"] = literal
	encoded, err := json.Marshal(body)
	testutil.FailErr(t, "encode literal output", err)
	message.Content = string(encoded)
	parts := projectCommandResult(message, api.MessageTextParts(message))
	if len(parts) != 4 || !strings.Contains(parts[3].Content, "\n"+literal+"\n") {
		t.Fatalf("stream bytes were decoded twice: %+v", parts)
	}
}

func TestCommandProvenanceSnapshotsAreDetached(t *testing.T) {
	message := commandResultMessage(t)
	message.ToolResult.Invocation.Failure = &api.InvocationFailure{Code: "original"}
	captured := CommandProvenance(message.ToolResult)
	*message.ToolResult.CommandProgram.StatusCode = 0
	message.ToolResult.Invocation.Failure.Code = "changed"
	restored := &api.ToolResult{Tool: "command", ToolCallID: "call"}
	captured.Restore(restored)
	if *restored.CommandProgram.StatusCode != 2 || restored.Invocation.Failure.Code != "original" {
		t.Fatalf("caller changed captured facts: %+v", restored)
	}
	restored.Invocation.Failure.Code = "modified first restore"
	captured.Restore(restored)
	if restored.Invocation.Failure.Code != "original" {
		t.Fatal("restored facts mutated provenance")
	}
}

func TestCommandProjectionRetainsStreamLineEndingsAndWhitespace(t *testing.T) {
	for _, text := range []string{"  leading and trailing  ", "first\r\nsecond\r\n", "literal\\n", "```~~~\n  "} {
		message := commandResultMessage(t)
		var body map[string]any
		testutil.FailErr(t, "decode fixture", json.Unmarshal([]byte(message.Content), &body))
		body["stdout"] = text
		raw, err := json.Marshal(body)
		testutil.FailErr(t, "encode stream fixture", err)
		message.Content = string(raw)
		projected := Project([]api.Message{message})
		if !strings.Contains(projected[len(projected)-1].Content, text) {
			t.Fatalf("stream bytes changed: %q / %q", text, projected[len(projected)-1].Content)
		}
	}
}

func TestCommandProjectionLeavesUnknownPayloadShapesIntact(t *testing.T) {
	for _, change := range []func(map[string]any){
		func(m map[string]any) { m["program_id"] = "other" },
		func(m map[string]any) { m["state"] = "unknown" },
		func(m map[string]any) { delete(m, "status") },
		func(m map[string]any) { m["status"] = 0 },
		func(m map[string]any) { m["stdout"] = 42 },
		func(m map[string]any) { m["refusal"] = "not an object" },
		func(m map[string]any) { m["refusal"].(map[string]any)["code"] = "OTHER" },
	} {
		message := commandResultMessage(t)
		var body map[string]any
		testutil.FailErr(t, "decode result", json.Unmarshal([]byte(message.Content), &body))
		change(body)
		raw, err := json.Marshal(body)
		testutil.FailErr(t, "encode unsupported result", err)
		message.Content = string(raw)
		parts := api.MessageTextParts(message)
		got := projectCommandResult(message, parts)
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(parts)
		if string(a) != string(b) {
			t.Fatalf("unknown result was reinterpreted: %s", a)
		}
	}
}

func TestCommandProjectionKeepsRuntimeFailuresAsNativeOutput(t *testing.T) {
	message := commandResultMessage(t)
	status := 1
	message.ToolResult.CommandProgram.State = "completed"
	message.ToolResult.CommandProgram.StatusCode = &status
	message.ToolResult.CommandProgram.StopCode = ""
	body, err := json.Marshal(map[string]any{"program_id": "program", "state": "completed", "status": 1, "stdout": "", "stderr": "EOFError: EOF when reading a line\n"})
	testutil.FailErr(t, "encode native failure", err)
	message.Content = string(body)
	parts := projectCommandResult(message, api.MessageTextParts(message))
	if len(parts) != 2 || parts[0].Source != "command_metadata" || parts[1].Source != "command_stderr" || !strings.Contains(parts[1].Content, "EOFError") {
		t.Fatalf("runtime output became a host refusal: %+v", parts)
	}
}

func TestCommandProjectionKeepsOnlyModelMetadataAndStripsTerminalSequences(t *testing.T) {
	message := commandResultMessage(t)
	var body map[string]any
	testutil.FailErr(t, "decode command fixture", json.Unmarshal([]byte(message.Content), &body))
	body["stdout"] = "\x1b[32mhello\x1b[0m \x1b]8;;https://example.invalid\x1b\\world\x1b]8;;\a"
	body["outputs"] = []any{map[string]any{
		"stream": "stdout", "output_path": "@output/a&b>c", "total_bytes": 7, "total_lines": 3, "truncated": true,
		"omitted_lines": 1, "omitted_bytes": 3, "head_end_byte": 2, "inline_budget_bytes": 10,
		"ref": strings.Repeat("x", 1024),
	}}
	body["nonzero_executions"] = []any{map[string]any{
		"status_code": 2, "span": map[string]any{"line": 9, "column": 2}, "execution_id": strings.Repeat("x", 1024),
	}}
	encoded, err := json.Marshal(body)
	testutil.FailErr(t, "encode command fixture", err)
	message.Content = string(encoded)
	parts := projectCommandResult(message, api.MessageTextParts(message))
	if len(parts) != 4 || !strings.Contains(parts[3].Content, "hello world") || strings.ContainsRune(parts[3].Content, '\x1b') {
		t.Fatalf("projected stream = %+v", parts)
	}
	metadata := parts[1].Content
	if len(metadata) >= 512 || !strings.Contains(metadata, "@output/a&b>c") {
		t.Fatalf("projected metadata = %s", metadata)
	}
	for _, key := range []string{"program_id", "stdout_ref", "executed_children", "uncertain_effects", "omitted_bytes", "ref", "execution_id", "column"} {
		if strings.Contains(metadata, "`"+key+"`") || strings.Contains(metadata, "\""+key+"\"") {
			t.Errorf("unexpected field %s in %s", key, metadata)
		}
	}
	if message.Content != string(encoded) {
		t.Fatal("command result projection changed retained bytes")
	}
}

func TestCommandResultProjectionPreservesChangedFilesMetadata(t *testing.T) {
	status := 0
	body, err := json.Marshal(map[string]any{
		"program_id":              "prog-effects",
		"state":                   "completed",
		"status":                  status,
		"stdout":                  "",
		"stderr":                  "",
		"executed_children":       1,
		"completed_effects":       3,
		"uncertain_effects":       0,
		"changed_files":           []string{"$scratch/docker-compose.yml", "src/app.go"},
		"omitted_changed_files":   1,
		"changed_files_path":      "$output/prog-effects.effects",
		"changed_files_truncated": true,
	})
	testutil.FailErr(t, "encode command result with changed files", err)
	message := api.Message{
		ID:        "msg-effects",
		Role:      api.MessageRoleTool,
		Origin:    api.MessageOriginTool,
		Authority: api.ContentAuthorityNone,
		TrustTier: api.ContentTrustTierUntrusted,
		Content:   string(body),
		ToolResult: &api.ToolResult{
			Tool:       "command",
			ToolCallID: "call-effects",
			Content:    string(body),
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{ID: "inv-effects", Tool: "command", ToolCallID: "call-effects", Invoked: true},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              "prog-effects",
				ParentReceiptID: "inv-effects",
				State:           "completed",
				StatusCode:      &status,
			},
		},
	}
	parts := projectCommandResult(message, api.MessageTextParts(message))
	if len(parts) != 1 {
		t.Fatalf("expected 1 metadata part, got %d: %+v", len(parts), parts)
	}
	meta := parts[0].Content
	for _, want := range []string{
		`"changed_files":["$scratch/docker-compose.yml","src/app.go"]`,
		`"omitted_changed_files":1`,
		`"changed_files_path":"$output/prog-effects.effects"`,
		`"changed_files_truncated":true`,
	} {
		if !strings.Contains(meta, want) {
			t.Fatalf("projected command metadata missing %s:\n%s", want, meta)
		}
	}
}

func TestCommandProvenanceRetainsHistoricalFormToolsAndRejectsSwappedIdentities(t *testing.T) {
	status := 0
	for _, tool := range []string{"summarize", "survey_repo", "code_rewrite", "verify"} {
		result := &api.ToolResult{
			Tool:       tool,
			ToolCallID: "call-" + tool,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:         "inv-" + tool,
				Tool:       tool,
				ToolCallID: "call-" + tool,
				Invoked:    true,
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              "prog-" + tool,
				ParentReceiptID: "inv-" + tool,
				State:           "completed",
				StatusCode:      &status,
			},
		}
		prov := CommandProvenance(result)
		if prov == nil {
			t.Fatalf("CommandProvenance(%q) = nil, want bound provenance", tool)
		}
		restored := &api.ToolResult{Tool: tool, ToolCallID: "call-" + tool}
		prov.Restore(restored)
		if restored.Invocation == nil || restored.CommandProgram == nil || restored.Invocation.Tool != tool || restored.CommandProgram.ID != "prog-"+tool {
			t.Fatalf("Restore(%q) = %+v, want invocation and program restored", tool, restored)
		}
		swappedRestore := &api.ToolResult{Tool: "command", ToolCallID: "call-" + tool}
		prov.Restore(swappedRestore)
		if swappedRestore.Invocation != nil || swappedRestore.CommandProgram != nil {
			t.Fatalf("Restore(%q onto command) attached swapped receipts: %+v", tool, swappedRestore)
		}
	}

	for _, pair := range [][2]string{
		{"summarize", "command"},
		{"summarize", "survey_repo"},
		{"survey_repo", "command"},
		{"command", "summarize"},
	} {
		result := &api.ToolResult{
			Tool:       pair[0],
			ToolCallID: "call-swap",
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:         "inv-swap",
				Tool:       pair[1],
				ToolCallID: "call-swap",
				Invoked:    true,
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              "prog-swap",
				ParentReceiptID: "inv-swap",
				State:           "completed",
				StatusCode:      &status,
			},
		}
		if prov := CommandProvenance(result); prov != nil {
			t.Fatalf("CommandProvenance(result=%q, inv=%q) = %+v, want nil for swapped identity", pair[0], pair[1], prov)
		}
	}

	// Retired tools that merely have "command" as a successor (not prior
	// tool-and-command-form programs) must NOT be trusted for CommandProvenance.
	for _, nonCommandBacked := range []string{"read", "edit", "replace_lines", "jq_edit", "find"} {
		result := &api.ToolResult{
			Tool:       nonCommandBacked,
			ToolCallID: "call-" + nonCommandBacked,
			Outcome:    api.ToolResultOutcomeCompleted,
			Invocation: &api.InvocationReceipt{
				ID:         "inv-" + nonCommandBacked,
				Tool:       nonCommandBacked,
				ToolCallID: "call-" + nonCommandBacked,
				Invoked:    true,
			},
			CommandProgram: &api.CommandProgramReceipt{
				ID:              "prog-" + nonCommandBacked,
				ParentReceiptID: "inv-" + nonCommandBacked,
				State:           "completed",
				StatusCode:      &status,
			},
		}
		if prov := CommandProvenance(result); prov != nil {
			t.Fatalf("CommandProvenance(%q) = %+v, want nil for non-command-backed retired tool", nonCommandBacked, prov)
		}
	}

	// Behavioral witness: verify retains CommandProvenance (ProgramResultTool),
	// while stream-fence projection remains scoped strictly to "command", and
	// swapped/missing tool, invocation, call, or program identities fail closed.
	verifyMsg := commandResultMessage(t)
	verifyMsg.ToolResult.Tool = "verify"
	verifyMsg.ToolResult.Invocation.Tool = "verify"
	verifyMsg.ToolResult.CommandProgram.State = "completed"
	verifyMsg.ToolResult.CommandProgram.StatusCode = &status
	if CommandProvenance(verifyMsg.ToolResult) == nil {
		t.Fatal("verify must retain bound CommandProvenance per ProgramResultTool")
	}
	inParts := []api.MessageContentPart{{Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, Content: verifyMsg.Content}}
	outParts := projectCommandResult(verifyMsg, inParts)
	if len(outParts) != 1 || outParts[0].Source != "" {
		t.Fatalf("verify should not split into command stream fences, got %+v", outParts)
	}
	for _, neg := range []struct {
		name   string
		mutate func(r *api.ToolResult)
	}{
		{"swapped invocation tool", func(r *api.ToolResult) { r.Invocation.Tool = "command" }},
		{"missing invocation id", func(r *api.ToolResult) { r.Invocation.ID = "" }},
		{"missing program id", func(r *api.ToolResult) { r.CommandProgram.ID = "" }},
		{"mismatched parent receipt id", func(r *api.ToolResult) { r.CommandProgram.ParentReceiptID = "other-inv" }},
		{"mismatched tool call id", func(r *api.ToolResult) { r.Invocation.ToolCallID = "other-call" }},
		{"uninvoked completed", func(r *api.ToolResult) { r.Invocation.Invoked = false }},
	} {
		clone := *verifyMsg.ToolResult
		inv := *verifyMsg.ToolResult.Invocation
		prog := *verifyMsg.ToolResult.CommandProgram
		clone.Invocation = &inv
		clone.CommandProgram = &prog
		neg.mutate(&clone)
		if prov := CommandProvenance(&clone); prov != nil {
			t.Fatalf("verify negative control %q: CommandProvenance = %+v, want nil", neg.name, prov)
		}
	}
}
