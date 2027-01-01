package native

import (
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// EndsTurn reports whether the call ended or parked its turn. A record row does
// so whatever became of the rest of its call.
func EndsTurn(toolName string, result *api.ToolResult) bool {
	if result != nil && result.TurnEffect != nil {
		return true
	}
	if result == nil || result.Outcome != api.ToolResultOutcomeCompleted {
		return false
	}
	return toolcontract.IsClass(toolName, toolcontract.ClassEndsWorkerCycle)
}
