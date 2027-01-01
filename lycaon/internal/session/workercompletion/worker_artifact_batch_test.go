package workercompletion

import (
	"encoding/json"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// What a worker's call changed is there, whether or not the call completed.
func TestArtifactProofFollowsTheRecordedChange(t *testing.T) {
	for _, outcome := range []api.ToolResultOutcome{api.ToolResultOutcomeCompleted, api.ToolResultOutcomeError, api.ToolResultOutcomeRejected} {
		for _, changed := range []bool{true, false} {
			messages := []api.Message{
				{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "read-1", Name: "read"}, {ID: "run-1", Name: "command"}}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "read-1", Outcome: api.ToolResultOutcomeCompleted}},
				{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "run-1", Outcome: outcome, FilesChanged: &changed}},
			}
			if got := childChangedFiles(messages); got != changed {
				t.Errorf("%s command with files changed %t: proof = %t", outcome, changed, got)
			}
		}
	}
}

// A result stored before the host recorded files_changed shows a change by its edits alone.
func TestArtifactProofReadsAResultStoredBeforeTheField(t *testing.T) {
	for stored, want := range map[string]bool{
		`{"tool_call_id":"run-1","outcome":"completed","file_edits":[{"root_id":"r1","path":"a.go","before":"a","after":"b"}]}`: true,
		`{"tool_call_id":"run-1","outcome":"completed","file_edits_omitted":1}`:                                                 true,
		`{"tool_call_id":"run-1","outcome":"completed"}`:                                                                        false,
	} {
		var result api.ToolResult
		testutil.FailErr(t, "decode the stored result", json.Unmarshal([]byte(stored), &result))
		messages := []api.Message{
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "run-1", Name: "edit"}}},
			{Role: api.MessageRoleTool, ToolResult: &result},
		}
		if got := childChangedFiles(messages); got != want {
			t.Errorf("%s: proof = %t, want %t", stored, got, want)
		}
	}
}

// Nothing proves that a worker made no change when the record of its call is lost.
func TestArtifactProofKeepsALostRecordOpen(t *testing.T) {
	for unknown, want := range map[bool]artifactProof{true: artifactUndetermined, false: artifactAbsent} {
		messages := []api.Message{
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "run-1", Name: "command"}}},
			{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "run-1", Outcome: api.ToolResultOutcomeError, FilesChangedUnknown: unknown}},
		}
		if got := childHadImplementerArtifact(t.Context(), "", "", messages, nil, nil); got != want {
			t.Errorf("changes unknown %t: proof = %v, want %v", unknown, got, want)
		}
		if got := childHadImplementerArtifact(t.Context(), "", "", messages, nil, &WorkspaceChangeObservation{}); got != artifactAbsent {
			t.Errorf("changes unknown %t, compared tree without a change: proof = %v, want absent", unknown, got)
		}
	}
}
