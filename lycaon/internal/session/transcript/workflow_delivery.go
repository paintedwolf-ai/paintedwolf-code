package transcript

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) DeliveredWorkflowPhase(ctx context.Context, sessionID, runID, phase string) (bool, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.turnStore == nil || m.people == nil) || strings.TrimSpace(runID) == "" {
		return false, nil
	}
	messages, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return false, err
	}
	since := api.UserIntentBoundary(messages)
	for i := len(messages) - 1; i >= 0 && i >= since; i-- {
		msg := messages[i]
		if msg.Role == api.MessageRoleAssistant && msg.Kind == api.MessageKindCompletionReport &&
			(msg.DraftStatus == "" || msg.DraftStatus == api.DraftStatusCommitted) &&
			msg.Visibility == api.MessageVisibilityTranscript && msg.WorkflowRunID == runID &&
			msg.CompletionReport != nil && msg.CompletionReport.Scope == api.CompletionReportScopePhase &&
			msg.CompletionReport.Phase == phase && (msg.Grounding == nil || !msg.Grounding.EvidenceOptional) {
			return true, nil
		}
	}
	return false, nil
}
