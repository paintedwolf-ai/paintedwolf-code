package loopwake

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"
)

// SleepMover identifies who can end an armed sleep.
type SleepMover string

const (
	// SleepMoverHost holds an activity lease until a host event or timer fires.
	SleepMoverHost SleepMover = "host"
	// SleepMoverUser waits without an activity lease.
	SleepMoverUser SleepMover = "user"
)

// OwesFutureWork reports whether the host will act on this sleep unprompted.
func (m SleepMover) OwesFutureWork() bool { return m == SleepMoverHost }

// WaitLease is one edge of the armed-sleep activity lease.
type WaitLease struct {
	ActivityID string
	SessionID  string
	Active     bool
	StartedAt  time.Time
	Triggers   []WaitTrigger
	Handles    []string
	Delivery   api.WaitDeliveryState
	// Tool and ToolCallID name the call that parked the session, if one did.
	Tool       string
	ToolCallID string
}

// openWaitLeaseLocked opens a lease for a host-mover sleep.
func openWaitLeaseLocked(st *sessionSleep, sessionID string, mover SleepMover) WaitLease {
	if st == nil || !mover.OwesFutureWork() {
		return WaitLease{}
	}
	st.activityID = uuid.NewString()
	st.activityStartedAt = time.Now().UTC()
	st.activityDelivery = api.WaitDeliveryStateWaiting
	return currentWaitLeaseLocked(st, sessionID, true)
}

// closeWaitLeaseLocked returns a terminal edge for publication after unlocking.
func closeWaitLeaseLocked(st *sessionSleep, sessionID string) (WaitLease, bool) {
	if st == nil || strings.TrimSpace(st.activityID) == "" {
		return WaitLease{}, false
	}
	lease := currentWaitLeaseLocked(st, sessionID, false)
	st.activityID = ""
	st.activityStartedAt = time.Time{}
	return lease, true
}

func currentWaitLeaseLocked(st *sessionSleep, sessionID string, active bool) WaitLease {
	handles := slices.Concat(st.processHandles, st.workerHandles, st.watchHandles)
	return WaitLease{
		ActivityID: st.activityID,
		SessionID:  sessionID,
		Active:     active,
		StartedAt:  st.activityStartedAt,
		Triggers:   slices.Clone(st.waitTriggers),
		Handles:    normalizeProcessHandles(handles),
		Delivery:   st.activityDelivery,
		Tool:       st.caller.tool,
		ToolCallID: st.caller.toolCallID,
	}
}

// WaitReportPending announces that a selected process exited before its report arrived.
func (l *Waits) WaitReportPending(ctx context.Context, sessionID, handle string) {
	if l == nil || handle == "" {
		return
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	defer st.mu.Unlock()
	matchesHandle := slices.Contains(st.processHandles, handle)
	if len(st.conditions) > 0 {
		matchesHandle = conditionsMatchHandle(st.conditions, WaitTriggerProcessDone, handle)
	}
	if st.activityID == "" || st.activityDelivery != api.WaitDeliveryStateWaiting || !matchesHandle {
		return
	}
	st.activityDelivery = api.WaitDeliveryStateReportPending
	l.publishWaitLease(ctx, currentWaitLeaseLocked(st, sessionID, true))
}

// beginWaitDelivery transfers a resolved lease's activity to its delivery receipt.
func (l *Waits) beginWaitDelivery(ctx context.Context, sessionID, callID string) WaitLease {
	if l == nil {
		return WaitLease{}
	}
	value, ok := l.sleep.Load(sessionID)
	if !ok {
		return WaitLease{}
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.activityID == "" || (callID != "" && st.caller.toolCallID != callID) {
		return WaitLease{}
	}
	st.activityDelivery = api.WaitDeliveryStateDelivering
	lease, _ := closeWaitLeaseLocked(st, sessionID)
	lease.Active = true
	l.publishWaitLease(ctx, lease)
	lease.Active = false
	return lease
}
