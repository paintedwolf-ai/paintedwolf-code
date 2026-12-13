package wiring

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// AssertSessionNotStuck fails when the session's active run is non-terminal and
// nothing can move it forward: no pending coordinator kick, loop wake, or
// in-flight worker. Such a session waits for the user to type.
func AssertSessionNotStuck(t *testing.T, h *Harness, ctx context.Context, sessionID string) {
	t.Helper()
	if h == nil {
		t.Fatal("AssertSessionNotStuck: nil harness")
	}
	state, err := inspectSessionForwardProgress(ctx, h, sessionID)
	testutil.FailErr(t, "inspectSessionForwardProgress", err)
	if state.terminal {
		return
	}
	if state.hasForwardProgress() {
		return
	}
	if isImplementWorkResting(ctx, h, sessionID, state) {
		return
	}
	t.Fatalf(`session is stuck: run %s in phase %q status %q has no path forward
  pending kick id     = %q
  pending loop wake = %q
  in-flight workers   = %d
A non-terminal run must have one of those, else the only way out is a fresh user prompt.`,
		state.runID, state.phase, state.status,
		state.pendingKickID, state.pendingTrigger, state.inFlightWorkers)
}

// sessionState collects forward-progress signals for one session.
type sessionState struct {
	runID           string
	phase           string
	status          string
	terminal        bool
	pendingKickID   string
	pendingTrigger  string
	inFlightWorkers int
}

func (s sessionState) hasForwardProgress() bool {
	return s.pendingKickID != "" || s.pendingTrigger != "" || s.inFlightWorkers > 0
}

// isImplementWorkResting reports an ambient implement work phase at rest with no pending
// host hooks, the steady state after a build-loop cycle.
func isImplementWorkResting(ctx context.Context, h *Harness, sessionID string, st sessionState) bool {
	if h == nil || h.Workflows.Manager == nil || st.phase != "work" || st.hasForwardProgress() {
		return false
	}
	run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sessionID)
	if err != nil || run == nil || run.WorkflowID != "implement" {
		return false
	}
	return true
}

func inspectSessionForwardProgress(ctx context.Context, h *Harness, sessionID string) (sessionState, error) {
	st := sessionState{}
	if h.Workflows.Manager != nil {
		run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sessionID)
		if err != nil {
			return st, err
		}
		if run != nil {
			st.runID = run.ID
			st.phase = run.CurrentPhase
			st.status = string(run.Status)
			st.terminal = runstate.IsTerminal(run.Status)
		}
	}
	if h.Sessions.Manager != nil {
		if id, ok := h.Sessions.Manager.Runner.Coordinator.Kicks().PeekPendingKickID(sessionID); ok {
			st.pendingKickID = id
		}
		if trigger, ok := h.Sessions.Manager.Runner.Coordinator.CoordinatorLoop().Nudges.Pending(sessionID); ok {
			st.pendingTrigger = string(trigger)
		}
		sess, err := h.Store.Sessions.Get(ctx, sessionID)
		if err != nil {
			return st, err
		}
		if sess != nil {
			var facts workeroutcomes.WorkerFactsPort
			if h.Boards != nil {
				reader := h.Boards.WorkerReader()
				facts = workeroutcomes.WorkerFactsPort{
					Records:      reader.Records,
					Decisions:    reader.Decisions,
					Readiness:    workeroutcomes.WorkerReadiness(reader.Readiness),
					ApprovalWait: reader.ApprovalWait,
				}
			}
			var ledger workeroutcomes.ParentLedger
			var bounded workeroutcomes.BoundedParentLedger
			if h.Workers != nil && h.Workers.Queue != nil {
				ledger = h.Workers.Queue
				bounded = h.Workers.Queue.ParentReads
			}
			reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
				ProjectID:            sess.ProjectID,
				CoordinatorSessionID: sessionID,
				WorkerEnabled:        ledger != nil && !sess.IsWorkerChild(),
				Ledger:               ledger,
				BoundedLedger:        bounded,
				Facts:                facts,
			})
			if err != nil {
				return st, err
			}
			if !reading.Known {
				return st, reading.Unknown
			}
			work := reading.Work()
			// Count only active queued/running producers; bare parked jobs, Asking
			// decisions, approval waits, and pending deliveries alone are not producers.
			st.inFlightWorkers = work.RunningCount + work.QueuedCount
		}
	}
	st.phase = strings.TrimSpace(st.phase)
	return st, nil
}
