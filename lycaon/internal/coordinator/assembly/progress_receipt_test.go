package assembly

import (
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestProgressSnapshotForTurn(t *testing.T) {
	const state = `{"rows":[{"id":"p1"}],"unaccounted_results":[]}`
	for _, tc := range []struct {
		name, receipt, callID, want string
		outcome                     api.ToolResultOutcome
	}{
		{"same snapshot", `{"snapshot":{"unaccounted_results":[],"rows":[{"id":"p1"}]}}`, "call", "", api.ToolResultOutcomeCompleted},
		{"different row", `{"snapshot":{"unaccounted_results":[],"rows":[{"id":"p2"}]}}`, "call", state, api.ToolResultOutcomeCompleted},
		{"pending result", `{"snapshot":{"unaccounted_results":["result"],"rows":[{"id":"p1"}]}}`, "call", state, api.ToolResultOutcomeCompleted},
		{"rejected", `{"snapshot":` + state + `}`, "call", state, api.ToolResultOutcomeRejected},
		{"unpaired", `{"snapshot":` + state + `}`, "other", state, api.ToolResultOutcomeCompleted},
		{"shortened", `{"snapshot":`, "call", state, api.ToolResultOutcomeCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := []api.Message{{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "call", Name: "update_progress"}}}, {Role: api.MessageRoleTool, Content: tc.receipt, ToolResult: &api.ToolResult{Tool: "update_progress", ToolCallID: tc.callID, Outcome: tc.outcome}}}
			if got := progressSnapshotForTurn(state, history); got != tc.want {
				t.Fatalf("snapshot = %q, want %q", got, tc.want)
			}
		})
	}
}
