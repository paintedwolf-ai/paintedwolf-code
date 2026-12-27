package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type StopRepairKey struct{}

func WithStopRepair(ctx context.Context) context.Context {
	return context.WithValue(ctx, StopRepairKey{}, true)
}

func StopRepair(ctx context.Context) bool {
	repair, _ := ctx.Value(StopRepairKey{}).(bool)
	return repair
}

// StopSession cancels executable runs and preserves the ambient root.
func (m *Commands) StopSession(ctx context.Context, sessionID, reason string) error {
	if m == nil || m.Runs == nil {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return errors.New("session_id required")
	}
	// An earlier end of a run may still owe a part of its cleanup.
	m.Cleanup.Converge(ctx)
	guard := m.Admission.Guard(sessionID)
	guard.Lock()
	respawnAmbient, err := m.stopSessionRunsLocked(ctx, sessionID, reason)
	guard.Unlock()
	if err != nil {
		return err
	}
	if !respawnAmbient {
		return nil
	}
	if _, err := m.Ambient.EnsureSessionWorkflow(WithStopRepair(ctx), sessionID); err != nil {
		// Report ambient repair failure to the stop barrier.
		slog.ErrorContext(ctx, "respawn ambient run after session stop", "session_id", sessionID, "err", err)
		return err
	}
	return nil
}

// stopSessionRunsLocked ends what runs in the session. It reports whether the
// session needs a new ambient run.
func (m *Commands) stopSessionRunsLocked(ctx context.Context, sessionID, reason string) (bool, error) {
	ctx = runstate.WithoutExpectedRevision(ctx)
	for {
		var next sessionStop
		err := m.decideAnew(ctx, func() (*api.WorkflowRun, error) {
			var read *api.WorkflowRun
			var err error
			read, next, err = m.stopActiveRun(ctx, sessionID, reason)
			return read, err
		})
		if err != nil {
			return false, err
		}
		if next != stopGoesOn {
			return next == stopNeedsAmbient, nil
		}
	}
}

// sessionStop is what is left to do after one step of a session's stop.
type sessionStop int

const (
	stopGoesOn sessionStop = iota
	stopKeepsAmbient
	stopNeedsAmbient
)

// stopActiveRun ends the session's active run and returns the run it read.
func (m *Commands) stopActiveRun(ctx context.Context, sessionID, reason string) (*api.WorkflowRun, sessionStop, error) {
	active, err := m.Runs.ActiveBySession(ctx, sessionID)
	if err != nil {
		return nil, stopGoesOn, err
	}
	if active == nil {
		return nil, stopNeedsAmbient, nil
	}
	if runstate.IsAmbientRun(active) {
		return active, stopKeepsAmbient, nil
	}
	root := m.RootRun(ctx, active)
	if runstate.IsAmbientRun(root) {
		canceled, err := m.CancelRun(ctx, active.ID, active.Revision, reason, true)
		if err != nil {
			return active, stopGoesOn, err
		}
		if canceled.ParentRunID != nil && strings.TrimSpace(*canceled.ParentRunID) != "" && m.Settlement != nil {
			_, err = m.Settlement.ReconcileRun(ctx, strings.TrimSpace(*canceled.ParentRunID))
		}
		return active, stopGoesOn, err
	}

	posture := m.BaselinePosture(ctx, root, api.SessionPostureSpec)
	teardowns, err := m.Cleanup.ForSession(ctx, sessionID, reason)
	if err != nil {
		return root, stopGoesOn, err
	}
	runs, err := m.Trees.CancelActiveTree(ctx, root, reason, posture, teardowns)
	if err != nil {
		return root, stopGoesOn, err
	}
	for i := range runs {
		m.AfterCanceled(ctx, &runs[i], reason)
	}
	return root, stopNeedsAmbient, nil
}
