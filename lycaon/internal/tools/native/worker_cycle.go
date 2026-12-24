package native

import (
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerToolEndsCycle recognizes a call that delivered the worker's result, by
// any tool, or that paused the worker on a decision.
func WorkerToolEndsCycle(toolName string, result *api.ToolResult) bool {
	if result != nil && result.WorkerReport != nil {
		return true
	}
	if result == nil || result.Outcome != api.ToolResultOutcomeCompleted {
		return false
	}
	return toolcontract.IsClass(toolName, toolcontract.ClassEndsWorkerCycle)
}
