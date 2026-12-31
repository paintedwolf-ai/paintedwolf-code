package promptsource

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/session/turnclock"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every published lease edge reaches the turn clock, including when no event
// publisher is attached.
func TestPublishedWaitLeaseEdgesDriveTheTurnClock(t *testing.T) {
	sessionID := uuid.NewString()
	t.Cleanup(func() { progress.ForgetClock(sessionID) })
	clocks := turnclock.New(testutil.StandaloneChats{}, nil)
	loop := &Loop{Clocks: clocks}
	lease := loopwake.WaitLease{ActivityID: uuid.NewString(), SessionID: sessionID, Active: true}

	for _, active := range []bool{true, true, false} {
		lease.Active = active
		loop.PublishWaitLease(t.Context(), sessionID, lease)
		if !progress.Clock(sessionID).Running() {
			t.Fatalf("after the active=%v edge the clock stopped while the host owes the turn a wait", active)
		}
	}
	clocks.Begin(t.Context(), sessionID, false)()
	if progress.Clock(sessionID).Running() {
		t.Fatal("the successor run's end left the released wait counting")
	}
}
