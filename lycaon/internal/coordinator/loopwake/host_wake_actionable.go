package loopwake

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

func hasWorkerWakeObligation(state surface.ImplementSessionState) bool {
	return len(state.PendingOverlayIDs) > 0 || state.WorkersAsking > 0
}

// HostWakeActionableFromHistory reports whether a host wake has new work for the LLM.
func HostWakeActionableFromHistory(
	history []api.Message,
	state surface.ImplementSessionState,
) bool {
	if state.WorkerReadUnknown || state.BatchPhase == batch.PhaseClosed {
		return false
	}
	if hasWorkerWakeObligation(state) {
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
		// A host-held phase whose automatic advance failed must wake the coordinator
		// only while that run is still running in the held phase.
		if in.Wake == anchor.PhaseAdvanced && in.Env.Vars != nil {
			if phase, _ := in.Env.Vars["advance_held_phase"].(string); strings.TrimSpace(phase) != "" {
				if deps.ActiveRun != nil {
					run, err := deps.ActiveRun(ctx, in.SessionID)
					if err != nil {
						return api.WakeReasonLookupFailed
					}
					if run == nil || run.Status != api.WorkflowRunStatusRunning || run.CurrentPhase != strings.TrimSpace(phase) {
						return api.WakeReasonNonActionable
					}
				}
				return ""
			}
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
		if hasWorkerWakeObligation(state) {
			return ""
		}
		return api.WakeReasonNonActionable
	}
}
