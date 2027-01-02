package execution

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/policycode/registered"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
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
	calls        CallRecords
	rejects      *guidance.StaticRejectFormatter
	// finishAnswered closes a session's turns that a stored answer ended.
	finishAnswered func(ctx context.Context, sessionID string) error
}

// SetFinishAnswered sets what closes the turns that a stored answer ended.
func (m *Recovery) SetFinishAnswered(finish func(ctx context.Context, sessionID string) error) {
	m.finishAnswered = finish
}

// CallRecords reads what the owners of a call without a result recorded of it.
type CallRecords interface {
	// InterruptedChanges reports what became of the changes of an interrupted
	// call, or nil when it made none.
	InterruptedChanges(ctx context.Context, tool, sessionID, toolCallID string) (*toolrejection.ToolReject, error)
	CompletedCall(ctx context.Context, sessionID string, receipt api.InvocationReceipt) (CompletedCall, error)
}

// CompletedCall is what outlived the result of a completed call.
type CompletedCall struct {
	// Output is the call's stored output, or empty.
	Output string
	// Changed names the files and databases it changed.
	Changed []string
	// Worker names the worker it started or instructed.
	Worker string
}

// SetCallRecords sets where the results of calls without one are read from, and
// how a refusal is worded.
func (m *Recovery) SetCallRecords(calls CallRecords, rejects *guidance.StaticRejectFormatter) {
	m.calls, m.rejects = calls, rejects
}

func NewRecovery(sessionStore Sessions, turnStore Turns, transcript *transcript.Service, status *Status, rewinds *checkpointcontrol.Rewinds, codes registered.SessionCodes) *Recovery {
	return &Recovery{sessionStore: sessionStore, turnStore: turnStore, transcript: transcript, status: status, rewinds: rewinds, codes: codes}
}
func (m *Recovery) SetRecorder(recorder invocation.Recorder) { m.invocations = recorder }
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
