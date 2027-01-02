package messageview

import (
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// BatchHasUnsettledOwner reports whether a tool of the assistant message ended because its owner failed.
func BatchHasUnsettledOwner(history []api.Message, assistantMessageID string) bool {
	assistantMessageID = strings.TrimSpace(assistantMessageID)
	for _, msg := range history {
		if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
			continue
		}
		if assistantMessageID != "" && strings.TrimSpace(msg.ToolResult.AssistantMessageID) != assistantMessageID {
			continue
		}
		if resultHasOwnerFailed(msg.ToolResult) {
			return true
		}
	}
	return false
}

func resultHasOwnerFailed(tr *api.ToolResult) bool {
	if tr == nil || tr.Outcome != api.ToolResultOutcomeError {
		return false
	}
	for _, code := range tr.Codes {
		if strings.TrimSpace(code) == policycode.ToolOwnerFailed.String() {
			return true
		}
	}
	if tr.Invocation != nil && tr.Invocation.Failure != nil {
		return strings.TrimSpace(tr.Invocation.Failure.Code) == policycode.ToolOwnerFailed.String() &&
			strings.TrimSpace(tr.Invocation.Failure.Class) == api.FailureClassOwnerError
	}
	return false
}
