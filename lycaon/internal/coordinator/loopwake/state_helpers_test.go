package loopwake

import (
	"context"
	"strings"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func interruptedUntilForTest(l *Waits, sessionID string) time.Time {
	if l == nil {
		return time.Time{}
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.interruptedUntil
}
func sleepReasonForTest(l *Waits, sessionID string) string {
	if l == nil {
		return ""
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.reason
}
func sleepUntilForTest(l *Waits, sessionID string) time.Time {
	if l == nil {
		return time.Time{}
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.until
}
func waitSubscriptionForTest(l *WaitSubscriptions, sessionID string) []WaitTrigger {
	if l == nil {
		return nil
	}
	st := l.Waits.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]WaitTrigger(nil), st.waitTriggers...)
}
func waitLeaseOpenForTest(l *Waits, sessionID string) bool {
	if l == nil {
		return false
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return strings.TrimSpace(st.activityID) != ""
}
func evaluateForTest(l *Admission, ctx context.Context, sessionID string, wake anchor.ID) (allow bool, busy bool) {
	state, reason, _ := l.decision(ctx, sessionID, dispatchWake)
	return state == "" || reason == api.WakeReasonPromptActive, reason == api.WakeReasonPromptActive
}

// takeEndedWaits is a session's next turn opening with its ended waits.
func takeEndedWaits(t *testing.T, loop *LoopEngine, sessionID string) []awaitstore.Condition {
	t.Helper()
	var ended []awaitstore.Condition
	testutil.FailErr(t, "deliver ended waits", loop.Deliveries.DeliverEndedWaits(t.Context(), sessionID, func(wait EndedWait) error {
		ended = append(ended, wait.Condition)
		return nil
	}))
	return ended
}
