package loading

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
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
	if in.Recovery != nil && in.WorkerJobID == "" {
		if msg, ok := api.LastUserIntentMessage(history); ok {
			text := strings.TrimSpace(api.MessageUserInstructionContent(msg))
			return msg.ID, text, msg.ID != "" && text != "" && !m.RequestDecided(ctx, msg.ID)
		}
		return "", "", false
	}
	if in.HostSignal == nil && in.Recovery == nil {
		if text := in.UserInstruction(); text != "" {
			opening := strings.TrimSpace(openingMessageID)
			if opening == "" {
				opening = in.SubmissionMessageID()
			}
			return opening, text, opening == "" || !m.RequestDecided(ctx, opening)
		}
	}
	opening, text := continuedOpening(in.WorkerJobID, history, resolvedRequest)
	return opening, text, opening != "" && text != "" && !m.RequestDecided(ctx, opening)
}

// A reused child can contain assignments from several worker jobs.
func continuedOpening(jobID string, history []api.Message, request workflowfacts.ResolvedWorkflowRequest) (string, string) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return RequestOpening(history, request)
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
	opening, text := RequestOpening(history, request)
	return opening != "" && text != ""
}

func RequestOpening(history []api.Message, request workflowfacts.ResolvedWorkflowRequest) (string, string) {
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if request.OpeningMessageID != "" && msg.ID == request.OpeningMessageID && request.Text != "" {
			return msg.ID, request.Text
		}
		if request.RunID != "" && msg.WorkflowRunID != request.RunID {
			continue
		}
		if isUserInstruction(msg) {
			return msg.ID, strings.TrimSpace(api.MessageUserInstructionContent(msg))
		}
	}
	return request.OpeningMessageID, request.Text
}

func isUserInstruction(msg api.Message) bool {
	return api.IsUserInstructionMessage(msg) && strings.TrimSpace(msg.ID) != "" && strings.TrimSpace(api.MessageUserInstructionContent(msg)) != ""
}

// NewestUserInstruction is the last message a person wrote.
func NewestUserInstruction(history []api.Message) (api.Message, bool) {
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if isUserInstruction(msg) {
			return msg, true
		}
	}
	return api.Message{}, false
}

// visibleTurnOpening anchors a run that decides nothing to the visible turn
// it belongs to. A run that just recorded a visible turn opener, such as a
// standing watch run's prompt, belongs to it; otherwise the run continues its
// request's opening, or the newest visible opener when there is none.
func visibleTurnOpening(sess *api.Session, recorded, requested string, history []api.Message) string {
	if sess.IsWorkerChild() {
		return requested
	}
	newest, found := api.LastUserIntentMessage(history)
	if found && strings.TrimSpace(recorded) != "" && newest.ID == strings.TrimSpace(recorded) {
		return newest.ID
	}
	if requested != "" || !found {
		return requested
	}
	return newest.ID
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
func (m *Service) beginUndecidedTurn(ctx context.Context, sess *api.Session, history []api.Message, surfaceID, profileID, openingMessageID string) {
	if strings.TrimSpace(openingMessageID) == "" {
		openingMessageID = NewestUserMessageID(history)
	}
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
