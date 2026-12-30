package inputs

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/publication"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Cards) AppendAnnouncement(ctx context.Context, sessionID string, msg *api.Message) {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) || msg == nil {
		return
	}
	if err := m.Transcript.Append(ctx, sessionID, *msg); err != nil {
		// The stable message id turns the immediate retry into one logical append.
		_ = m.Transcript.Append(ctx, sessionID, *msg)
	}
}
func (m *Cards) StampFeedbackAnswer(ctx context.Context, sessionID, runID, phaseID, answer, answererID string) {
	if m == nil || (m.SessionStore == nil || m.TranscriptStore == nil) || strings.TrimSpace(answer) == "" {
		return
	}
	msgs, err := m.TranscriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		meta := msgs[i].WorkflowFeedback
		if meta == nil || meta.PhaseID != phaseID || msgs[i].WorkflowRunID != runID {
			continue
		}
		if strings.TrimSpace(meta.Answer) != "" {
			return
		}
		updated := msgs[i]
		metaCopy := *meta
		metaCopy.Answer = strings.TrimSpace(answer)
		if id := strings.TrimSpace(answererID); id != "" {
			metaCopy.ResolvedBy = "user"
			metaCopy.ResolvedByPersonID = id
		}
		updated.WorkflowFeedback = &metaCopy
		if _, err := m.TranscriptStore.UpdateMessage(ctx, sessionID, updated.ID, updated); err != nil {
			return
		}
		m.Transcript.PublishPatch(ctx, sessionID, updated)
		return
	}
}

type Cards struct {
	SessionStore    Sessions
	TranscriptStore Transcript
	Transcript      *publication.Messages
	answered        answeredAsks
}
