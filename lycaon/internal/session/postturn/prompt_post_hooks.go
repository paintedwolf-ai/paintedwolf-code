package postturn

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func turnCalledUpdateProgress(turnTools []string) bool {
	for _, tool := range turnTools {
		if strings.TrimSpace(tool) == toolcontract.ToolUpdateProgress {
			return true
		}
	}
	return false
}

// Ended is a turn that the hooks follow.
type Ended struct {
	SessionID, ProfileID string
	// AnswerID is the message the turn ended with, or empty.
	AnswerID string
	Tools    []string
}

// After runs post-turn hooks. Workers skip phase-exit, progress, and grounding.
func (m *Service) After(ctx context.Context, turn Ended) error {
	sessionID, turnTools := turn.SessionID, turn.Tools
	isWorker := false
	if m.sessionStore != nil && m.transcriptStore != nil {
		if sess, err := m.sessionStore.Get(ctx, strings.TrimSpace(sessionID)); err == nil &&
			sess != nil && sess.IsWorkerChild() {
			isWorker = true
		}
	}
	if isWorker {
		return nil
	}
	defer m.commitFeedback(ctx, turn)
	if m.WorkflowExit(ctx, sessionID, turn.ProfileID, turnTools) {
		return nil
	}
	m.ProgressMissing(ctx, sessionID, turnTools)
	if m.grounding == nil {
		return nil
	}
	if err := m.grounding.AfterPrompt(ctx, sessionID, turnTools); err != nil {
		var nudge *guidance.ErrGroundingNudge
		if errors.As(err, &nudge) {
			m.guidance.QueueAdvisories(ctx, sessionID, nudge.Nudges())
			return nil
		}
		if errors.Is(err, guidance.ErrGroundingEscalated) {
			return err
		}
		slog.WarnContext(ctx, "grounding post-turn evaluation failed", "session_id", sessionID, "error", err)
	}
	return nil
}

// commitFeedback commits feedback on the turn that just ended with that turn, on
// every way out of the hooks, so it reads as history and not as a condition on the
// next user message. A failed take stays staged and arrives with the next turn.
func (m *Service) commitFeedback(ctx context.Context, turn Ended) {
	if m.guidance == nil {
		return
	}
	if _, err := m.guidance.TakeTurnPolicy(ctx, turn.SessionID, turn.AnswerID); err != nil {
		slog.WarnContext(ctx, "post-turn feedback not committed", "session_id", turn.SessionID, "err", err)
	}
}

// ProgressMissing nudges the coordinator to author a progress checklist via
// update_progress when it attempts progress-gated tools without a checklist.
func (m *Service) ProgressMissing(ctx context.Context, sessionID string, turnTools []string) {
	if m == nil || m.progress == nil {
		return
	}
	if m.sessionStore != nil && m.transcriptStore != nil {
		if sess, err := m.sessionStore.Get(ctx, strings.TrimSpace(sessionID)); err == nil && sess != nil {
			if sess.Posture == api.SessionPostureSpec || sess.Mode == api.SessionModeAsk || sess.IsWorkerChild() {
				return
			}
		}
	}
	if turnCalledUpdateProgress(turnTools) {
		return
	}
	if reach := toolreach.FromContext(ctx); reach.Known() {
		reachableTools := make([]string, 0, len(turnTools))
		for _, tool := range turnTools {
			if reach.Status(strings.TrimSpace(tool)) != toolreach.Absent {
				reachableTools = append(reachableTools, tool)
			}
		}
		turnTools = reachableTools
	}
	if !progress.TurnHasProgressGatedTool(turnTools) {
		return
	}
	if snapshot, err := m.progress.Snapshot(ctx, sessionID); err != nil || !snapshot.Missing() {
		return
	}
	m.guidance.Emit(ctx, sessionID, anchor.ProgressMissing, anchor.Envelope{Vars: map[string]any{
		"tool": progress.FirstProgressGatedTool(turnTools),
	}})
}
