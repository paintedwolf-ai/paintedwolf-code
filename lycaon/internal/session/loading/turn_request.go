package loading

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResolvedRequest supplies a coordinator's resolved workflow request.
func (m *Service) ResolvedRequest(ctx context.Context, sess *api.Session) (workflowfacts.ResolvedWorkflowRequest, error) {
	if m == nil || m.workflows == nil || sess == nil || sess.IsWorkerChild() {
		return workflowfacts.ResolvedWorkflowRequest{}, nil
	}
	return m.workflows.ResolvedRequest(ctx, sess.ID)
}

// Request reuses the decision recorded for an opening, including an abstention.
func (m *Service) Request(ctx context.Context, in promptinput.Input, history []api.Message, openingMessageID string, resolvedRequest workflowfacts.ResolvedWorkflowRequest) (string, string, bool) {
	if in.WorkerJobID == "" && in.HostSignal != nil && in.HostSignal.TranscriptVisible && in.HostSignal.Kind == api.MessageKindStandingWatchPrompt {
		return strings.TrimSpace(openingMessageID), "", false
	}
	if !in.IsHostTurn() && in.Recovery == nil {
		if text := in.UserInstruction(); text != "" {
			opening := strings.TrimSpace(openingMessageID)
			if opening == "" {
				opening = in.SubmissionMessageID()
			}
			return opening, text, opening == "" || !m.RequestDecided(ctx, opening)
		}
	}
	opening, text := continuedOpening(in, history, resolvedRequest)
	if in.Recovery != nil && (opening == "" || text == "") && !in.IsHostTurn() {
		if fallback := in.UserInstruction(); fallback != "" {
			fbOpening := strings.TrimSpace(openingMessageID)
			if fbOpening == "" {
				fbOpening = in.SubmissionMessageID()
			}
			return fbOpening, fallback, fbOpening == "" || !m.RequestDecided(ctx, fbOpening)
		}
	}
	return opening, text, opening != "" && text != "" && !m.RequestDecided(ctx, opening)
}

// A reused child can contain assignments from several worker jobs.
func continuedOpening(in promptinput.Input, history []api.Message, request workflowfacts.ResolvedWorkflowRequest) (string, string) {
	jobID := strings.TrimSpace(in.WorkerJobID)
	if jobID == "" {
		return requestOpening(history, request, in.Recovery != nil)
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if msg.Kind == api.MessageKindWorkerAssignment && msg.WorkerID == jobID {
			return msg.ID, strings.TrimSpace(api.MessageUserInstructionContent(msg))
		}
	}
	return "", ""
}

// HasRequest keeps the wake actionable when the request cannot be read.
func (m *Service) HasRequest(ctx context.Context, sess *api.Session, history []api.Message) bool {
	if sess == nil || sess.IsWorkerChild() {
		return true
	}
	request, err := m.ResolvedRequest(ctx, sess)
	if err != nil {
		turnLoadLog.Warn("workflow request unreadable", "session_id", sess.ID, "error", err)
		return true
	}
	opening, _ := requestOpening(history, request, false)
	return opening != ""
}

// A watch supplies its own request. Its visible prompt anchors receipts without
// ranking the host text as a person's instruction. A request answered on its card
// opens there. A prompt that only attaches something opens a request without text,
// unless the chat has one with text.
func requestOpening(history []api.Message, request workflowfacts.ResolvedWorkflowRequest, recovery bool) (string, string) {
	wordless := ""
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if msg.Kind == api.MessageKindStandingWatchPrompt && msg.Origin == api.MessageOriginHost && api.IsUserIntentMessage(msg) &&
			(request.RunID == "" || msg.WorkflowRunID == request.RunID || msg.ID == request.OpeningMessageID) {
			return msg.ID, ""
		}
		if request.OpeningMessageID != "" && msg.ID == request.OpeningMessageID && request.Text != "" {
			return msg.ID, request.Text
		}
		if request.RunID != "" && msg.WorkflowRunID != request.RunID {
			continue
		}
		if card := msg.WorkflowFeedback; card != nil && card.PhaseID == runstate.WorkflowRequestFeedbackID && card.Answer != "" && request.Text != "" {
			return msg.ID, request.Text
		}
		// Recovery resumes the visible turn. A wake may reuse a later direction.
		if recovery && !api.IsUserIntentMessage(msg) {
			continue
		}
		if isUserInstruction(msg) {
			return msg.ID, strings.TrimSpace(api.MessageUserInstructionContent(msg))
		}
		if wordless == "" && api.IsUserInstructionMessage(msg) {
			wordless = strings.TrimSpace(msg.ID)
		}
	}
	if request.Text == "" {
		return wordless, ""
	}
	return request.OpeningMessageID, request.Text
}

func isUserInstruction(msg api.Message) bool {
	return api.IsUserInstructionMessage(msg) && strings.TrimSpace(msg.ID) != "" && strings.TrimSpace(api.MessageUserInstructionContent(msg)) != ""
}

// RequestDecided preserves standing when prior decisions cannot be read.
func (m *Service) RequestDecided(ctx context.Context, openingMessageID string) bool {
	if m == nil || m.turnStore == nil {
		return true
	}
	receipts, err := m.turnStore.ListTurnLoadReceiptsForTurns(ctx, []string{openingMessageID})
	if err != nil {
		// An unreadable ledger keeps the standing surface rather than re-deciding it.
		turnLoadLog.Warn("turn load receipts unreadable", "opening_message_id", openingMessageID, "error", err)
		return true
	}
	for _, receipt := range receipts {
		if receipt.Trigger == store.TurnLoadTriggerTurn {
			return true
		}
	}
	return false
}

// beginUndecidedTurn preserves applicable guidance when no task can be resolved.
func (m *Service) beginUndecidedTurn(ctx context.Context, sess *api.Session, surfaceID, profileID, openingMessageID string) {
	rootCount := m.Workspace.RootCount(ctx, sess)
	surf, _ := m.turnToolSets(ctx, sess, profileID, surfaceID, rootCount)
	decidedBefore := m.DecidedBefore(ctx, sess.ID)
	m.Ledger.BeginUndecidedTurn(sess.ID, turnload.TurnOpening{
		OpeningMessageID: openingMessageID,
		Immediate:        surf.Immediate,
		Loadable:         surf.Loadable,
		Authorized:       surf.Authorized,
		Identities:       surf.Identities,
		Boundary:         m.Boundary(ctx, sess, decidedBefore),
		HistoryEpoch:     m.HistoryEpoch(ctx, sess),
	})
}
