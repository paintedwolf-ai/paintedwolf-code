package loopwake

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

// HostWakeActionableFromHistory reports whether a host wake has new work for the LLM.
func HostWakeActionableFromHistory(
	history []api.Message,
	state surface.ImplementSessionState,
) bool {
	if state.BatchPhase == batch.PhaseClosed {
		return false
	}
	if len(state.PendingOverlayIDs) > 0 {
		return true
	}
	// needs_decision stays actionable while sibling workers are in flight.
	if historyHasNeedsDecision(history) {
		return true
	}
	if state.WorkersInFlight != 0 {
		return false
	}
	// A committed report settles this user-intent window until newer worker
	// evidence or another explicit machine obligation arrives.
	if intentHasSettledCloseout(history) {
		return false
	}
	return true
}

func historyHasNeedsDecision(history []api.Message) bool {
	seen := make(map[string]bool)
	for i, since := len(history)-1, api.UserIntentBoundary(history); i >= since; i-- {
		msg := history[i]
		if msg.Role == api.MessageRoleAssistant && msg.Visibility == api.MessageVisibilityTranscript && isCloseoutAnswer(msg) {
			break
		}
		ws := msg.WorkerSummary
		if ws == nil || seen[ws.WorkerID] {
			continue
		}
		seen[ws.WorkerID] = true
		if ws.Status == api.WorkerSummaryStatusNeedsDecision {
			return true
		}
	}
	return false
}

// intentHasSettledCloseout reports a committed report or prose answer in the current
// user-intent window with no newer worker summary or tool step to reconcile.
func intentHasSettledCloseout(history []api.Message) bool {
	since := api.UserIntentBoundary(history)
	if since < 0 {
		since = 0
	}
	lastCloseout := -1
	lastWorker := -1
	for i := since; i < len(history); i++ {
		m := history[i]
		if m.Role == api.MessageRoleAssistant && m.Visibility == api.MessageVisibilityTranscript {
			switch {
			case m.DraftStatus == api.DraftStatusStep:
				// A later tool step reopens the intent.
				lastCloseout = -1
			case isCloseoutAnswer(m):
				lastCloseout = i
			}
		}
		if m.WorkerSummary != nil {
			lastWorker = i
		}
	}
	return lastCloseout >= 0 && lastCloseout > lastWorker
}

// isCloseoutAnswer reports a completion report or a committed prose draft.
func isCloseoutAnswer(m api.Message) bool {
	return m.Kind == api.MessageKindCompletionReport ||
		(m.Kind == api.MessageKindDraft && m.DraftStatus == api.DraftStatusCommitted)
}

// HostWakeActionableDeps loads transcript context for skip-turn policy.
type HostWakeActionableDeps struct {
	GetMessages           func(ctx context.Context, sessionID string) ([]api.Message, error)
	GetSession            func(ctx context.Context, sessionID string) (*api.Session, error)
	ImplementSessionState func(ctx context.Context, sess *api.Session) surface.ImplementSessionState
	ActiveRun             func(ctx context.Context, sessionID string) (*api.WorkflowRun, error)
	// WorkflowObligationsOpen reports unmet phase gates on the active running
	// workflow; open obligations keep every host wake actionable.
	WorkflowObligationsOpen func(ctx context.Context, sessionID string) bool
	// HasRequest reports whether the chat holds a request a turn could serve.
	HasRequest func(ctx context.Context, sessionID string, history []api.Message) bool
}

// BuildHostWakeActionable returns a LoopDeps.HostWakeActionable closure.
func BuildHostWakeActionable(deps HostWakeActionableDeps) func(ctx context.Context, in HostWakeActionableInput) api.WakeReason {
	return func(ctx context.Context, in HostWakeActionableInput) api.WakeReason {
		var msgs []api.Message
		if deps.GetMessages != nil {
			var err error
			if msgs, err = deps.GetMessages(ctx, in.SessionID); err != nil {
				return api.WakeReasonLookupFailed
			}
		}
		// A turn without a request takes no load decision and has nothing to answer.
		if deps.HasRequest != nil && !deps.HasRequest(ctx, in.SessionID, msgs) {
			return api.WakeReasonNoRequest
		}
		// A completed answer in the preceding phase cannot settle the new phase's explicit request.
		if prompt := in.Env.PhaseEntryPrompt; in.Wake == anchor.PhaseAdvanced && prompt != nil {
			if deps.ActiveRun == nil {
				return api.WakeReasonLookupFailed
			}
			run, err := deps.ActiveRun(ctx, in.SessionID)
			if err != nil {
				return api.WakeReasonLookupFailed
			}
			if run == nil || run.Status != api.WorkflowRunStatusRunning || run.ID != prompt.RunID || run.CurrentPhase != prompt.PhaseID || run.Revision != prompt.Revision {
				return api.WakeReasonNonActionable
			}
			return ""
		}
		if deps.WorkflowObligationsOpen != nil && deps.WorkflowObligationsOpen(ctx, in.SessionID) {
			return ""
		}
		if deps.GetMessages == nil {
			return ""
		}
		state := surface.ImplementSessionState{}
		if deps.GetSession != nil && deps.ImplementSessionState != nil {
			sess, sessErr := deps.GetSession(ctx, in.SessionID)
			if sessErr != nil {
				return api.WakeReasonLookupFailed
			}
			if sess != nil {
				state = deps.ImplementSessionState(ctx, sess)
			}
		}
		if state.WorkerReadUnknown {
			return api.WakeReasonLookupFailed
		}
		if !HostWakeActionableFromHistory(msgs, state) {
			return api.WakeReasonNonActionable
		}
		if deps.ActiveRun == nil {
			return ""
		}
		run, err := deps.ActiveRun(ctx, in.SessionID)
		if err != nil {
			return api.WakeReasonLookupFailed
		}
		if run != nil && run.Status == api.WorkflowRunStatusRunning {
			return ""
		}
		// Without a running workflow, only pending promotion or a worker decision is actionable.
		if len(state.PendingOverlayIDs) > 0 || historyHasNeedsDecision(msgs) {
			return ""
		}
		return api.WakeReasonNonActionable
	}
}
