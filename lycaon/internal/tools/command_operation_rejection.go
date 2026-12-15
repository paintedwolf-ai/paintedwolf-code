package tools

import (
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"strings"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// CommandOperationReject identifies an exact operation name without activating a tool.
func CommandOperationReject(name string) *toolrejection.ToolReject {
	if !toolcontract.IsCommandOperation(name) {
		return nil
	}
	return &toolrejection.ToolReject{Code: policycode.ToolCommandOperation, Data: map[string]any{"need": name}}
}

// OrchestrationFacts captures turn state for a write denial. Each caller
// decides whether the write is denied and supplies its operation details.
func (turn InvocationTurn) OrchestrationFacts(profileID, tool string) map[string]any {
	return map[string]any{
		"tool":                tool,
		"profile":             profileID,
		"turn_surface":        strings.TrimSpace(turn.TurnSurfaceID),
		"workers_in_flight":   turn.WorkersInFlight,
		"results_pending":     turn.ResultsPending,
		"direct_work_returns": turn.DirectWorkReturns,
	}
}
