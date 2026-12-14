package native

import (
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerToolEndsCycle recognizes an accepted worker completion or decision pause.
func WorkerToolEndsCycle(toolName string, result *api.ToolResult) bool {
	if result == nil || result.Outcome != api.ToolResultOutcomeCompleted {
		return false
	}
	return toolcontract.IsClass(toolName, toolcontract.ClassEndsWorkerCycle)
}
