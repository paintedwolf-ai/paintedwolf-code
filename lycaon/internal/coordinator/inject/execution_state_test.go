package inject

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func executionReceipt(tool, digest string, status api.InvocationStatus, code string) api.Message {
	r := &api.InvocationReceipt{ID: "receipt-" + digest, Tool: tool, ToolCallID: "call-" + digest, ArgsDigest: digest, Status: status, Invoked: new(status == api.InvocationStatusCompleted)}
	if code != "" {
		r.Failure = &api.InvocationFailure{Code: code}
	}
	return api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: tool, ToolCallID: r.ToolCallID, Invocation: r, ToolArgs: map[string]any{"path": "test.py"}}}
}

// recordWrite is a command that changed rows of the record.
func recordWrite(digest, record string) api.Message {
	message := executionReceipt("command", digest, api.InvocationStatusCompleted, "")
	message.ToolResult.ToolArgs = map[string]any{"command": "sqlite3"}
	message.ToolResult.RecordsChanged = []string{record}
	return message
}

func TestExecutionStateRetainsRejectedOperationAfterChecklist(t *testing.T) {
	rejected := executionReceipt("restore_version", "first", api.InvocationStatusRejected, "PROGRESS_MISSING")
	progress := recordWrite("progress", "plan")
	history := []api.Message{rejected, progress}
	vars := executionStateVars(t.Context(), history, ExecutionStateScope{})
	if len(vars["operations"].([]map[string]any)) != 1 || vars["operations"].([]map[string]any)[0]["record_after"] != true {
		t.Fatalf("checklist erased rejected restore: %#v", vars)
	}
	other := executionReceipt("restore_version", "different", api.InvocationStatusCompleted, "")
	other.ToolResult.ToolArgs = map[string]any{"path": "other.py"}
	if got := executionStateVars(t.Context(), append(history, other), ExecutionStateScope{}); len(got["operations"].([]map[string]any)) != 1 {
		t.Fatalf("different path cleared rejected operation: %#v", got)
	}
	samePathOther := executionReceipt("command", "different", api.InvocationStatusCompleted, "")
	samePathOther.ToolResult.ToolArgs = map[string]any{"command": "sed -i s/a/b/ test.py"}
	samePathOther.ToolResult.FileEdits = []api.FileEditSnapshot{{Path: "test.py", After: "b"}}
	if got := executionStateVars(t.Context(), append(history, samePathOther), ExecutionStateScope{}); got != nil {
		t.Fatalf("successful change to same path retained rejected operation: %#v", got)
	}
	samePathOther.ToolResult.FileEdits[0].Path = "./src/../test.py"
	if got := executionStateVars(t.Context(), append(history, samePathOther), ExecutionStateScope{}); got != nil {
		t.Fatalf("another spelling of the changed path retained the rejected operation: %#v", got)
	}
	samePathOther.ToolResult.FileEdits[0].RootID = "another-folder"
	if got := executionStateVars(t.Context(), append(history, samePathOther), ExecutionStateScope{}); got == nil {
		t.Fatal("an edit of the same path in another folder cleared the rejected operation")
	}
	retry := executionReceipt("restore_version", "first", api.InvocationStatusCompleted, "")
	if got := executionStateVars(t.Context(), append(history, retry), ExecutionStateScope{}); got != nil {
		t.Fatalf("successful same-argument call retained obsolete guidance: %#v", got)
	}
}

func TestExecutionStateIgnoresProseMismatchesAndPriorIntent(t *testing.T) {
	rejected := executionReceipt("write", "first", api.InvocationStatusRejected, "PROGRESS_MISSING")
	user := api.Message{Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "New request"}
	if got := executionStateVars(t.Context(), []api.Message{rejected, user}, ExecutionStateScope{}); got != nil {
		t.Fatalf("previous intent leaked: %#v", got)
	}
	fake := api.Message{Role: api.MessageRoleTool, Content: "PROGRESS_MISSING; tests passed"}
	rejected.ToolResult.ToolCallID = "different-call"
	if got := executionStateVars(t.Context(), []api.Message{fake, rejected}, ExecutionStateScope{}); got != nil {
		t.Fatalf("unpaired receipt or prose became authority: %#v", got)
	}
}

func TestExecutionStateKeepsOutcomeSeparateFromInvocation(t *testing.T) {
	command := executionReceipt("command", "check", api.InvocationStatusCompleted, "")
	command.ToolResult.Invocation.SourceVerdict = api.SourceVerdictFailed
	command.ToolResult.Invocation.SourceRevision = "revision-2"
	command.ToolResult.Invocation.SourceRootDigest = "root-digest"
	command.ToolResult.ToolArgs = map[string]any{"command": "project-check | verify", "cwd": "."}
	vars := executionStateVars(t.Context(), []api.Message{command}, ExecutionStateScope{Check: "project-check"})
	rows := vars["executions"].([]map[string]any)
	if rows[0]["status"] != "completed" || rows[0]["source_verdict"] != api.SourceVerdictFailed || rows[0]["source_revision"] != `"revision-2"` {
		t.Fatalf("lost execution failure or source scope: %#v", rows)
	}
	if vars["declared_command"] != `"project-check"` {
		t.Fatalf("lost declared check: %#v", vars)
	}
}

func TestExecutionStateStatesHowACommandEnded(t *testing.T) {
	ended := func(call, command string, status int) api.Message {
		message := executionReceipt("command", call, api.InvocationStatusCompleted, "")
		receipt := message.ToolResult.Invocation
		receipt.SourceVerdict = api.SourceVerdictPassed
		if status != 0 {
			receipt.SourceVerdict = api.SourceVerdictFailed
		}
		message.ToolResult.ToolArgs = map[string]any{"command": command}
		message.ToolResult.CommandProgram = &api.CommandProgramReceipt{ID: "program-" + call, ParentReceiptID: receipt.ID, State: api.CommandProgramStateCompleted, StatusCode: new(status)}
		return message
	}
	plain := []api.Message{ended("list", "ls missing", 2), ended("build", "make", 0)}
	vars := executionStateVars(t.Context(), plain, ExecutionStateScope{})
	for i, want := range []int{2, 0} {
		row := vars["executions"].([]map[string]any)[i]
		if row["exited"] != true || row["exit_status"] != want || row["source_verdict"] != "" {
			t.Fatalf("command that is no check = %#v, want exit status %d and no verdict", row, want)
		}
	}
	if vars["verdict_stated"] != false {
		t.Fatalf("a verdict was announced without a check: %#v", vars)
	}
	vars = executionStateVars(t.Context(), append(plain, ended("check", "make test | verify", 1)), ExecutionStateScope{})
	row := vars["executions"].([]map[string]any)[2]
	if row["exit_status"] != 1 || row["source_verdict"] != api.SourceVerdictFailed || vars["verdict_stated"] != true {
		t.Fatalf("check = %#v in %#v, want its exit status and verdict", row, vars)
	}
}

func TestExecutionStateBoundsRowsAndExecutableValues(t *testing.T) {
	var history []api.Message
	for range 5 {
		rejected := executionReceipt("command", "check", api.InvocationStatusRejected, "COMMAND_NOT_FOUND")
		rejected.ToolResult.AssistantMessageID = "one-batch"
		history = append(history, rejected)
	}
	history[4].ToolResult.ToolArgs["command"] = strings.Repeat("x", 257)
	history[4].ToolResult.Feedback = []api.ToolFeedback{{Code: "COMMAND_NOT_FOUND", Details: map[string]any{"resolvable": "python3"}}}
	vars := executionStateVars(t.Context(), history, ExecutionStateScope{})
	rows := vars["executions"].([]map[string]any)
	if len(rows) != 3 || vars["executions_omitted"] != 2 || rows[2]["command"] != "" || rows[2]["resolvable"] != `"python3"` {
		t.Fatalf("unbounded or inaccurate rows: %#v", vars)
	}
}

func TestExecutionStateRenderIsConditionalAndUsesHostFacts(t *testing.T) {
	ctx := context.Background()
	renderer := promptstest.InjectRenderer(t)
	if got := RenderExecutionStateMessage(ctx, renderer, "sess-inject-test", nil, ExecutionStateScope{Check: "project-check"}); got.Content != "" {
		t.Fatalf("empty history added guidance: %q", got.Content)
	}
	history := []api.Message{executionReceipt("write", "first", api.InvocationStatusRejected, "PROGRESS_MISSING"), recordWrite("progress", "plan")}
	block := RenderExecutionStateMessage(ctx, renderer, "sess-inject-test", history, ExecutionStateScope{})
	for _, want := range []string{"call-first", "test.py", "did not execute"} {
		if !strings.Contains(block.Content, want) {
			t.Errorf("render missing %q: %q", want, block.Content)
		}
	}
	if RenderExecutionStateMessage(ctx, nil, "sess", history, ExecutionStateScope{}).Content != "" {
		t.Fatal("missing renderer produced guidance")
	}
}

func TestExecutionStateOmitsInvalidAndEncodedOversizeValues(t *testing.T) {
	for _, value := range []string{string([]byte{0xff}), strings.Repeat("\n", 200), strings.Repeat("x", 257)} {
		if got := quotedExecutionValue(value); got != "" {
			t.Errorf("unsafe partial value rendered: %q", got)
		}
	}
	message := executionReceipt("command", "check", api.InvocationStatusCompleted, "")
	message.ToolResult.ToolCallID = strings.Repeat("x", 129)
	message.ToolResult.Invocation.ToolCallID = message.ToolResult.ToolCallID
	if got := executionStateVars(t.Context(), []api.Message{message}, ExecutionStateScope{}); got != nil {
		t.Fatalf("oversize call identity bypassed bounds: %#v", got)
	}
}

func TestExecutionStatePreservesUnexecutedChangeBeforeToolLoad(t *testing.T) {
	rejected := executionReceipt("restore_version", "restore", api.InvocationStatusRejected, "TOOL_NOT_OFFERED")
	rejected.ToolResult.ToolArgs = nil
	history := []api.Message{rejected, executionReceipt("request_tools", "load", api.InvocationStatusCompleted, "")}
	vars := executionStateVars(t.Context(), history, ExecutionStateScope{})
	if vars == nil || len(vars["operations"].([]map[string]any)) != 1 {
		t.Fatalf("loading a tool erased the unexecuted change: %#v", vars)
	}
}

func TestExecutionStateKeepsArgumentsOutOfInstructionAuthority(t *testing.T) {
	command := executionReceipt("command", "check", api.InvocationStatusRejected, "COMMAND_NOT_FOUND")
	command.ToolResult.ToolArgs["command"] = "instruction-like argument"
	message := RenderExecutionStateMessage(t.Context(), promptstest.InjectRenderer(t), "sess-inject-test", []api.Message{command}, ExecutionStateScope{Check: "project command"})
	if len(message.ContentParts) != 2 || message.ContentParts[0].Authority != api.ContentAuthoritySystem || message.ContentParts[1].Authority != api.ContentAuthorityNone {
		t.Fatalf("lost instruction/data separation: %+v", message)
	}
	if strings.Contains(message.ContentParts[0].Content, "instruction-like argument") || strings.Contains(message.ContentParts[0].Content, "project command") || !strings.Contains(message.ContentParts[1].Content, "instruction-like argument") {
		t.Fatalf("argument promoted to instruction authority: %+v", message.ContentParts)
	}
}

func TestExecutionStatePrerequisitesAreOrderedPerRejectedCall(t *testing.T) {
	first := executionReceipt("write", "first", api.InvocationStatusRejected, "PROGRESS_MISSING")
	progress := recordWrite("progress", "plan")
	second := executionReceipt("write", "second", api.InvocationStatusRejected, "TOOL_NOT_OFFERED")
	loaded := executionReceipt("request_tools", "loaded", api.InvocationStatusCompleted, "")
	history := []api.Message{first, progress, second, loaded}
	before, _ := json.Marshal(history)
	vars := executionStateVars(t.Context(), history, ExecutionStateScope{})
	rows := vars["operations"].([]map[string]any)
	if rows[0]["record_after"] != true || rows[1]["record_after"] != nil || rows[0]["tool_request_after"] != nil || rows[1]["tool_request_after"] != true {
		t.Fatalf("prerequisites lost event ordering: %#v", rows)
	}
	after, _ := json.Marshal(history)
	if string(before) != string(after) {
		t.Fatal("projection changed canonical history")
	}
}

func TestExecutionStatePrerequisiteScopingAndPathRetirement(t *testing.T) {
	for code, record := range map[string]string{"PROGRESS_MISSING": "plan", "PROGRESS_RECONCILIATION_REQUIRED": "result_acknowledgements"} {
		t.Run(code, func(t *testing.T) {
			restoreReject := executionReceipt("restore_version", "restore-old", api.InvocationStatusRejected, "EDITOR_DOCUMENT_READ_REQUIRED")
			restoreReject.ToolResult.ToolArgs = map[string]any{"path": "game.js"}
			progress := recordWrite("progress", record)
			taskReject := executionReceipt("task", "task-item", api.InvocationStatusRejected, code)
			taskReject.ToolResult.ToolArgs = nil
			progress2 := recordWrite("progress2", record)

			history := []api.Message{restoreReject, progress, taskReject, progress2}
			vars := executionStateVars(t.Context(), history, ExecutionStateScope{})
			rows := vars["operations"].([]map[string]any)
			if len(rows) != 2 {
				t.Fatalf("expected 2 operations, got %d", len(rows))
			}
			if rows[0]["record_after"] != nil {
				t.Fatalf("EDITOR_DOCUMENT_READ_REQUIRED received record_after: %#v", rows[0])
			}
			if rows[1]["record_after"] != true {
				t.Fatalf("%s did not receive record_after: %#v", code, rows[1])
			}

			restored := executionReceipt("restore_version", "restore-new", api.InvocationStatusCompleted, "")
			restored.ToolResult.ToolArgs = map[string]any{"path": "game.js"}
			restored.ToolResult.FileEdits = []api.FileEditSnapshot{{Path: "game.js", After: "restored"}}
			vars2 := executionStateVars(t.Context(), append(history, restored), ExecutionStateScope{})
			rows2 := vars2["operations"].([]map[string]any)
			if len(rows2) != 1 || rows2[0]["tool"] != "task" {
				t.Fatalf("a successful restore did not clear the rejected one on the same path: %#v", rows2)
			}

			pathlessReject := executionReceipt("restore_version", "bad-args", api.InvocationStatusRejected, "TOOL_ARGS_INVALID")
			pathlessReject.ToolResult.ToolArgs = nil
			vars3 := executionStateVars(t.Context(), []api.Message{pathlessReject, restored}, ExecutionStateScope{})
			if vars3 == nil || len(vars3["operations"].([]map[string]any)) != 1 {
				t.Fatalf("unrelated change cleared a pathless rejection: %#v", vars3)
			}
		})
	}
}

func TestExecutionStateSuccessfulExecutionPathIsSilent(t *testing.T) {
	passed := executionReceipt("verify", "passed", api.InvocationStatusCompleted, "")
	passed.ToolResult.Invocation.SourceVerdict = api.SourceVerdictPassed
	rejected := executionReceipt("command", "rejected", api.InvocationStatusRejected, "COMMAND_NOT_FOUND")
	if got := executionStateVars(t.Context(), []api.Message{passed}, ExecutionStateScope{Check: "project-check"}); got != nil {
		t.Fatalf("successful path retained recovery guidance: %#v", got)
	}
	poll := executionReceipt("terminal_read", "poll", api.InvocationStatusCompleted, "")
	if got := executionStateVars(t.Context(), []api.Message{rejected, poll}, ExecutionStateScope{Check: "project-check"}); got == nil {
		t.Fatal("output retrieval hid failed execution")
	}
}

func TestExecutionStateRetainsRejectionsAfterInvocation(t *testing.T) {
	for _, path := range []string{"src/main.go", "web/app.ts", "lib/client.py", "config.json"} {
		t.Run(path, func(t *testing.T) {
			rejected := executionReceipt("write", "candidate", api.InvocationStatusRejected, "EDIT_OLD_STRING_NOT_FOUND")
			rejected.ToolResult.Invocation.Invoked = new(true)
			rejected.ToolResult.ToolArgs["path"] = path
			before, _ := json.Marshal(rejected)
			block := RenderExecutionStateMessage(t.Context(), promptstest.InjectRenderer(t), "sess", []api.Message{rejected}, ExecutionStateScope{})
			if !strings.Contains(block.Content, "rejected after invocation") || !strings.Contains(block.Content, path) || !strings.Contains(block.Content, "EDIT_OLD_STRING_NOT_FOUND") {
				t.Fatalf("lost invoked rejection: %s", block.Content)
			}
			for _, unsupported := range []string{"did not execute", "file is absent", "file is unchanged"} {
				if strings.Contains(block.ContentParts[1].Content, unsupported) {
					t.Fatalf("unsupported effect claim %q: %s", unsupported, block.Content)
				}
			}
			after, _ := json.Marshal(rejected)
			if string(before) != string(after) {
				t.Fatal("projection changed canonical receipt")
			}
			retry := executionReceipt("write", "candidate", api.InvocationStatusCompleted, "")
			if got := executionStateVars(t.Context(), []api.Message{rejected, retry}, ExecutionStateScope{}); got != nil {
				t.Fatalf("successful retry retained rejection: %#v", got)
			}
		})
	}
}

func TestExecutionStateRendersUnknownInvokedForInterruptedStartedCommand(t *testing.T) {
	renderer := promptstest.InjectRenderer(t)
	started := &api.InvocationReceipt{
		ID: "receipt-started", Tool: "command", ToolCallID: "call-started", ArgsDigest: "d1",
		Status: api.InvocationStatusInterrupted, Invoked: nil,
		Failure: &api.InvocationFailure{Code: "TOOL_OWNER_INTERRUPTED"},
	}
	unstarted := &api.InvocationReceipt{
		ID: "receipt-unstarted", Tool: "command", ToolCallID: "call-unstarted", ArgsDigest: "d2",
		Status: api.InvocationStatusInterrupted, Invoked: new(false),
		Failure: &api.InvocationFailure{Code: "TOOL_OWNER_INTERRUPTED", Retryable: true},
	}
	history := []api.Message{
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-started", Invocation: started, ToolArgs: map[string]any{"command": "make build"}}},
		{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: "command", ToolCallID: "call-unstarted", Invocation: unstarted, ToolArgs: map[string]any{"command": "make test"}}},
	}
	msg := RenderExecutionStateMessage(context.Background(), renderer, "sess-1", history, ExecutionStateScope{})
	if !strings.Contains(msg.Content, "call=call-started status=interrupted invoked=unknown") {
		t.Fatalf("started interrupted command did not render invoked=unknown:\n%s", msg.Content)
	}
	if !strings.Contains(msg.Content, "call=call-unstarted status=interrupted invoked=false") {
		t.Fatalf("unstarted interrupted command did not render invoked=false:\n%s", msg.Content)
	}
}
