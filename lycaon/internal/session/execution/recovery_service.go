package execution

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/visual"
)

// Recovery fences interrupted turns and restores missing tool projections.
type Recovery struct {
	sessionStore Sessions
	turnStore    Turns
	transcript   *transcript.Service
	status       *Status
	rewinds      *checkpointcontrol.Rewinds
	invocations  invocation.Recorder
	codes        registered.SessionCodes
	pictures     visual.Store
}

func NewRecovery(sessionStore Sessions, turnStore Turns, transcript *transcript.Service, status *Status, rewinds *checkpointcontrol.Rewinds, codes registered.SessionCodes) *Recovery {
	return &Recovery{sessionStore: sessionStore, turnStore: turnStore, transcript: transcript, status: status, rewinds: rewinds, codes: codes}
}
func (m *Recovery) SetRecorder(recorder invocation.Recorder) { m.invocations = recorder }

// SetPictures wires the store that holds the pictures of unanswered calls.
func (m *Recovery) SetPictures(store visual.Store) { m.pictures = store }

func (m *Recovery) InterruptTools(ctx context.Context, id string) error {
	interrupter, ok := m.invocations.(invocation.SessionProjectionRecoveryRecorder)
	if !ok {
		return nil
	}
	if _, err := interrupter.InterruptRunningSession(ctx, id); err != nil {
		return fmt.Errorf("interrupt tool invocations for session %s: %w", id, err)
	}
	if err := m.ReconcileToolResults(ctx, id); err != nil {
		return fmt.Errorf("reconcile tool results for session %s: %w", id, err)
	}
	return nil
}
