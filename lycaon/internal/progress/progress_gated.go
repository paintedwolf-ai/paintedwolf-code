package progress

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// TurnHasProgressGatedTool reports whether turnTools includes a progress-gated tool call.
func TurnHasProgressGatedTool(turnTools []string) bool {
	for _, tool := range turnTools {
		if IsProgressGatedTool(tool) {
			return true
		}
	}
	return false
}

// FirstProgressGatedTool returns the first progress-gated tool name in turnTools, or workers.insert when none
// is present (nudge template default).
func FirstProgressGatedTool(turnTools []string) string {
	for _, tool := range turnTools {
		if IsProgressGatedTool(tool) {
			return strings.TrimSpace(tool)
		}
	}
	return "workers.insert"
}

// ProgressGatedToolAttemptedSinceBoundary reports whether a progress-gated tool was attempted since
// sinceIdx, including one that was refused with PROGRESS_MISSING.
func ProgressGatedToolAttemptedSinceBoundary(history []api.Message, sinceIdx int) bool {
	return progressGatedToolSinceBoundary(history, sinceIdx, false)
}

func progressGatedToolSinceBoundary(history []api.Message, sinceIdx int, completedOnly bool) bool {
	for i := sinceIdx; i < len(history); i++ {
		msg := history[i]
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		// A command names its gated operation only through its refusal.
		if !IsProgressGatedTool(strings.TrimSpace(msg.ToolResult.Tool)) && !slices.Contains(msg.ToolResult.Codes, policycode.ProgressMissing.String()) {
			continue
		}
		if completedOnly && msg.ToolResult.Outcome != api.ToolResultOutcomeCompleted {
			continue
		}
		return true
	}
	return false
}
