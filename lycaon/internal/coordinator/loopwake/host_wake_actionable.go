package loopwake

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// hasWorkerWakeObligation reports a worker question, or open changes on a worker
// that is not still carrying on.
func hasWorkerWakeObligation(state surface.ImplementSessionState) bool {
	return state.WorkersAsking > 0 || state.HasWakeablePendingOverlay ||
		(len(state.PendingOverlayIDs) > 0 && state.WorkersInFlight == 0)
}

// HostWakeActionableFromHistory reports whether a host wake has new work for the LLM.
func HostWakeActionableFromHistory(
	history []api.Message,
	state surface.ImplementSessionState,
) bool {
	if state.WorkersUnread != nil || state.BatchPhase == batch.PhaseClosed {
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
	ActiveRunVars         func(ctx context.Context, runID string) (map[string]any, error)
	// WorkflowObligationsOpen reports unmet phase gates on the active running
	// workflow; open obligations keep every host wake actionable.
	WorkflowObligationsOpen func(ctx context.Context, sessionID string) (bool, error)
	// HasRequest reports whether the chat holds a request a turn could serve.
	HasRequest func(ctx context.Context, sessionID string, history []api.Message) bool
}

// BuildHostWakeActionable returns a LoopDeps.HostWakeActionable closure. With
// WakeReasonLookupFailed it says what could not be read, unless that is the
// state of the workers.
func BuildHostWakeActionable(deps HostWakeActionableDeps) func(ctx context.Context, in HostWakeActionableInput) (api.WakeReason, error) {
	return func(ctx context.Context, in HostWakeActionableInput) (api.WakeReason, error) {
		var msgs []api.Message
		if deps.GetMessages != nil {
			var err error
			if msgs, err = deps.GetMessages(ctx, in.SessionID); err != nil {
				return api.WakeReasonLookupFailed, err
			}
		}
		// A turn without a request takes no load decision and has nothing to answer.
		if deps.HasRequest != nil && !deps.HasRequest(ctx, in.SessionID, msgs) {
			return api.WakeReasonNoRequest, nil
		}
		// An open row is new work whatever the history says.
		if in.Owed {
			return "", nil
		}
		// A phase-scoped wake (held-step handoff or explicit phase-entry prompt)
		// applies only while that same run still stands in that phase and revision.
		if in.Wake == anchor.PhaseAdvanced {
			target := in.Env.AdvanceHeld
			if target == nil {
				target = in.Env.PhaseEntryPrompt
			}
			if target != nil {
				if deps.ActiveRun == nil {
					return api.WakeReasonLookupFailed, errors.New("active workflow run reader is not configured")
				}
				run, err := deps.ActiveRun(ctx, in.SessionID)
				if err != nil {
					return api.WakeReasonLookupFailed, err
				}
				var vars map[string]any
				if run != nil && deps.ActiveRunVars != nil {
					vars, err = deps.ActiveRunVars(ctx, run.ID)
					if err != nil {
						return api.WakeReasonLookupFailed, err
					}
				}
				if !phaseTargetApplies(run, vars, target) {
					return api.WakeReasonNonActionable, nil
				}
				return "", nil
			}
		}
		if deps.WorkflowObligationsOpen != nil {
			if open, err := deps.WorkflowObligationsOpen(ctx, in.SessionID); err != nil {
				return api.WakeReasonLookupFailed, err
			} else if open {
				return "", nil
			}
		}
		if deps.GetMessages == nil {
			return "", nil
		}
		state := surface.ImplementSessionState{}
		if deps.GetSession != nil && deps.ImplementSessionState != nil {
			sess, sessErr := deps.GetSession(ctx, in.SessionID)
			if sessErr != nil {
				return api.WakeReasonLookupFailed, sessErr
			}
			if sess != nil {
				state = deps.ImplementSessionState(ctx, sess)
			}
		}
		if state.WorkersUnread != nil {
			return api.WakeReasonLookupFailed, nil //nolint:nilerr // The reason says that the workers could not be read.
		}
		if !HostWakeActionableFromHistory(msgs, state) {
			return api.WakeReasonNonActionable, nil
		}
		if deps.ActiveRun == nil {
			return "", nil
		}
		run, err := deps.ActiveRun(ctx, in.SessionID)
		if err != nil {
			return api.WakeReasonLookupFailed, err
		}
		if run != nil && run.Status == api.WorkflowRunStatusRunning {
			return "", nil
		}
		// Without a running workflow, only pending promotion or a worker decision is actionable.
		if hasWorkerWakeObligation(state) {
			return "", nil
		}
		return api.WakeReasonNonActionable, nil
	}
}

func phaseTargetApplies(run *api.WorkflowRun, vars map[string]any, target *anchor.PhaseEntryPrompt) bool {
	if run == nil || target == nil || run.Status != api.WorkflowRunStatusRunning {
		return false
	}
	if target.RunID == "" || target.PhaseID == "" || target.EntryID <= 0 {
		return false
	}
	entryID := runstate.PhaseWakeFromVars(vars, run).EntryID
	return run.ID == target.RunID && run.CurrentPhase == target.PhaseID && entryID == target.EntryID
}
