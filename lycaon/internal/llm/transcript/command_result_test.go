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
	return api.Message{ID: "message", Role: api.MessageRoleTool, Origin: api.MessageOriginTool, Authority: api.ContentAuthorityNone, TrustTier: api.ContentTrustTierUntrusted, Content: string(body), ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call", Content: string(body), Outcome: api.ToolResultOutcomeCompleted, Invocation: &api.InvocationReceipt{ID: "invocation", Tool: "command", ToolCallID: "call", Invoked: new(true)}, CommandProgram: &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "invocation", State: "rejected", StatusCode: &status, StopCode: "COMMAND_SYNTAX_INVALID"}}}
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
		func(m *api.Message) { m.ToolResult.Invocation.Invoked = new(false) },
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
			Invocation: &api.InvocationReceipt{ID: "inv-effects", Tool: "command", ToolCallID: "call-effects", Invoked: new(true)},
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

// The model reads each ended job's report as text of its own, and its handle and
// the call for its output among the facts.
func TestCommandProjectionShowsEndedJobs(t *testing.T) {
	message := commandResultMessage(t)
	var body map[string]any
	testutil.FailErr(t, "decode command fixture", json.Unmarshal([]byte(message.Content), &body))
	body["ended_jobs"] = []map[string]any{{"handle": "job-1", "report": "first\nreport"}, {"handle": "job-2", "report": "second", "next_calls": []map[string]any{{"tool": "command", "args": map[string]any{"command": "read job-2"}}}}}
	body["not_started"] = []map[string]any{{"program": "/tool", "unset_variables": []string{"gone"}}}
	content, err := json.Marshal(body)
	testutil.FailErr(t, "encode command fixture", err)
	message.Content, message.ToolResult.Content = string(content), string(content)
	plain := len(projectCommandResult(commandResultMessage(t), api.MessageTextParts(commandResultMessage(t))))
	parts := projectCommandResult(message, api.MessageTextParts(message))
	if len(parts) != plain+2 {
		t.Fatalf("%d parts, want one for each ended job beside %d others", len(parts), plain)
	}
	facts := parts[1].Content
	for _, want := range []string{`"job-1"`, `"job-2"`, `"read job-2"`, `"/tool"`, `"gone"`} {
		if !strings.Contains(facts, want) {
			t.Errorf("the facts lack %s: %s", want, facts)
		}
	}
	if strings.Contains(facts, "second") || !strings.Contains(parts[2].Content, "first\nreport") || !strings.Contains(parts[3].Content, "second") {
		t.Errorf("the reports are not text of their own: %+v", parts)
	}
}
