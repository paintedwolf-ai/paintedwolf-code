package wiring

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// WaitForSessionIdleGate waits until the session can pass an idle gate: the
// coordinator loop has no pending or running host turn for it, the session
// reports idle, and its turn lock is free. A finished prompt may still have
// scheduled a follow-up wake that takes the turn lock asynchronously, so a
// test that rewinds or mutates right after a prompt must wait here first.
func WaitForSessionIdleGate(t *testing.T, h *Harness, ctx context.Context, sessionID string) {
	t.Helper()
	testutil.WaitFor(t, "the session is quiescent", func() bool { return SessionQuiescent(ctx, h, sessionID) })
}

// SessionQuiescent reports whether the session can pass an idle gate now.
func SessionQuiescent(ctx context.Context, h *Harness, sessionID string) bool {
	loop := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop()
	if loop.Admission.PromptExecutionActive(sessionID) || loop.Nudges.HasPendingLoopWakes(sessionID) || loop.Turns.Active(sessionID) {
		return false
	}
	sess, err := h.Store.Sessions.Get(ctx, sessionID)
	if err != nil || sess == nil || sess.Status != api.SessionStatusIdle {
		return false
	}
	unlock, free := h.Sessions.Manager.Runner.Execution.TryIdleMutation(sessionID)
	if !free {
		return false
	}
	unlock()
	return true
}
