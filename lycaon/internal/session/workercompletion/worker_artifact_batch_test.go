package workercompletion

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

// What a worker's call changed is there, whether or not the call completed.
func TestArtifactProofFollowsTheRecordedChange(t *testing.T) {
	for _, outcome := range []api.ToolResultOutcome{api.ToolResultOutcomeCompleted, api.ToolResultOutcomeError, api.ToolResultOutcomeRejected} {
		for _, changed := range []bool{true, false} {
			messages := []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "read-1", Name: "read"}, {ID: "run-1", Name: "command"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "read-1", Outcome: api.ToolResultOutcomeCompleted}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "run-1", Outcome: outcome, FilesChanged: changed}},
			}
			if got := childChangedFiles(messages); got != changed {
				t.Errorf("%s command with files changed %t: proof = %t", outcome, changed, got)
			}
		}
	}
}
