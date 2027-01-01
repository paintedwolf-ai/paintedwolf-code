//go:build budgets

package contract

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/pkg/api"
)

func measureExecutionStateBlock(ctx context.Context, renderer *prompts.InjectRenderer) string {
	var history []api.Message
	for i := range 4 {
		for _, tool := range []string{"write", "command"} {
			id := fmt.Sprintf("01234567-0123-4567-8901-%012d", i)
			receipt := &api.InvocationReceipt{ID: id, Tool: tool, ToolCallID: id, ArgsDigest: id, Status: api.InvocationStatusRejected, Invoked: new(true), Failure: &api.InvocationFailure{Code: "EDIT_OLD_STRING_NOT_FOUND"}}
			if tool == "command" {
				receipt.Status, receipt.Invoked, receipt.Failure = api.InvocationStatusCompleted, new(true), nil
				receipt.SourceVerdict, receipt.SourceRevision, receipt.SourceRootDigest = "failed", strings.Repeat("a", 64), strings.Repeat("b", 64)
			}
			var program *api.CommandProgramReceipt
			if tool == "command" {
				program = &api.CommandProgramReceipt{ID: "program-" + id, ParentReceiptID: id, State: api.CommandProgramStateCompleted, StatusCode: new(127)}
			}
			history = append(history, api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
				Tool: tool, ToolCallID: id, AssistantMessageID: fmt.Sprintf("batch-%d", i), Invocation: receipt, CommandProgram: program,
				ToolArgs: map[string]any{"verification": tool == "command", "command": strings.Repeat("c", 254), "path": strings.Repeat("p", 254), "cwd": "."},
			}})
		}
	}
	for _, tool := range []string{"skills_read", "request_tools"} {
		id := "call-" + tool
		history = append(history, api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{Tool: tool, ToolCallID: id, AssistantMessageID: "batch-3", Invocation: &api.InvocationReceipt{ID: id, Tool: tool, ToolCallID: id, Status: api.InvocationStatusCompleted, Invoked: new(true)}}})
	}
	return inject.RenderExecutionStateMessage(ctx, renderer, "sess-inject-test", history, inject.ExecutionStateScope{Check: "./task check"}).Content
}
