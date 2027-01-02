package compaction

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// A stored program result keeps its receipts through compaction after its tool
// is retired.
func TestRetiredProgramToolsKeepTheirReceiptsThroughCompaction(t *testing.T) {
	for _, tool := range []string{"summarize", "survey_repo"} {
		stored := api.Message{
			ID:      "msg",
			Role:    api.MessageRoleTool,
			Origin:  api.MessageOriginTool,
			Content: "internal/auth",
			ToolResult: &api.ToolResult{
				Tool:       tool,
				ToolCallID: "call",
				Content:    "internal/auth",
				Outcome:    api.ToolResultOutcomeCompleted,
				Invocation: &api.InvocationReceipt{ID: "inv", Tool: tool, ToolCallID: "call", Invoked: new(true)},
				CommandProgram: &api.CommandProgramReceipt{
					ID:              "prog",
					ParentReceiptID: "inv",
					State:           api.CommandProgramStateCompleted,
				},
			},
		}
		got := ContextMessageToAPI(ContextMessageFromAPI(stored)).ToolResult
		if got == nil || got.Invocation == nil || got.Invocation.Tool != tool || got.CommandProgram == nil || got.CommandProgram.ID != "prog" {
			t.Errorf("%s result after compaction = %+v", tool, got)
		}
	}
}
