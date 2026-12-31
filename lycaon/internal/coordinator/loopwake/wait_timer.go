package loopwake

import (
	"context"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"strings"
	"time"
)

func (l *Waits) enterSleep(ctx context.Context, sessionID string, arm sleepArm) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	ctx, finish, err := l.timerWork.Begin(ctx)
	if err != nil {
		return
	}
	defer finish()
	leaseID := strings.TrimSpace(arm.leaseID)
	leaseLookupFailed := false
	if leaseID == "" {
		if store := l.Subscriptions.durableWaitStore(); store != nil {
			lease, active, err := store.ForSession(ctx, sessionID)
			if err != nil {
				leaseLookupFailed = true
			} else if active {
				leaseID = strings.TrimSpace(lease.ID)
			}
		}
	}
	l.sleep.mu.Lock()
	if ctx.Err() != nil {
		l.sleep.mu.Unlock()
		return
	}
	triggers := arm.triggers
	if triggers == nil {
		triggers = DefaultCoordinatorWaitTriggers(l.Subscriptions.overlayPromoteDue(ctx, sessionID))
	}
	st := l.sleep.state(sessionID)
	// Preserve context values for the later timer wake.
	wakeCtx := context.WithoutCancel(ctx)

	st.mu.Lock()
	// A re-arm retires the previous lease before opening another.
	closed, hadLease := closeWaitLeaseLocked(st, sessionID)
	cancelSleepTimerLocked(st)
	st.armed = true
	st.brokenArm = sleepArm{}
	st.untilComplete = arm.untilComplete
	st.until = arm.until.UTC()
	st.interruptedUntil = time.Time{}
	st.reason = strings.TrimSpace(arm.reason)
	st.waitTriggers = dedupeWaitTriggers(triggers)
	st.conditions = cloneConditions(arm.conditions)
	st.processHandles = normalizeProcessHandles(arm.processHandles)
	st.workerHandles = normalizeProcessHandles(arm.workerHandles)
	st.watchHandles = normalizeProcessHandles(arm.watchHandles)
	st.refusalHandles = normalizeProcessHandles(arm.refusalHandles)
	st.mover = arm.mover
	st.caller = arm.caller
	st.holdKind = arm.holdKind
	st.origin = arm.origin
	st.trigger = strings.TrimSpace(arm.trigger)
	st.leaseID = leaseID
	st.turnID = strings.TrimSpace(arm.turnID)
	st.observedGen = arm.observedGen
	st.hasObservedGen = arm.hasObservedGen
	opened := openWaitLeaseLocked(st, sessionID, arm.mover)
	loopLogSleepDecision(sessionID, "arm", sleepLogFields{
		origin:     st.origin,
		holdOwner:  st.mover,
		holdKind:   st.holdKind,
		trigger:    st.trigger,
		leaseID:    st.leaseID,
		turnID:     st.turnID,
		toolCallID: st.caller.toolCallID,
		reason:     st.reason,
		until:      st.until,
	})
	generation := st.timerGeneration
	st.mu.Unlock()
	l.sleep.mu.Unlock()

	if hadLease {
		l.publishWaitLease(ctx, closed)
	}
	if opened.ActivityID != "" {
		l.publishWaitLease(ctx, opened)
	}

	st.mu.Lock()
	if st.armed && st.timerGeneration == generation && st.activityID == opened.ActivityID {
		l.armSleepTimerLocked(st, wakeCtx, sessionID, arm.reason, leaseLookupFailed)
	}
	st.mu.Unlock()
}
func (l *Waits) armSleepTimerLocked(st *sessionSleep, wakeCtx context.Context, sessionID, reason string, leaseLookupFailed bool) {
	if _, ok := waitTriggerSet(st.waitTriggers)[WaitTriggerTimer]; !ok {
		st.timer = nil
		return
	}
	remaining := time.Until(st.until)
	if remaining <= 0 {
		remaining = time.Millisecond
	}
	generation := st.timerGeneration
	armedLeaseID := strings.TrimSpace(st.leaseID)
	timerDone := make(chan struct{})
	st.timerDone = timerDone
	st.timer = time.AfterFunc(remaining, func() {
		defer close(timerDone)
		callbackCtx, finish, err := l.timerWork.Begin(wakeCtx)
		if err != nil {
			return
		}
		defer finish()
		wakeCtx = callbackCtx
		if wakeCtx.Err() != nil {
			return
		}
		st.mu.Lock()
		if st.timerGeneration != generation {
			st.mu.Unlock()
			return
		}
		until := st.until
		st.timer = nil
		st.timerGeneration++
		// The deadline also retires the activity lease.
		expired, hadLease := closeWaitLeaseLocked(st, sessionID)
		st.mu.Unlock()
		if hadLease {
			l.publishWaitLease(wakeCtx, expired)
		}
		shouldWake, settleErr := l.settleExpiredTimer(wakeCtx, sessionID, armedLeaseID, leaseLookupFailed, until)
		if settleErr != nil {
			if wakeCtx.Err() != nil {
				return
			}
			if l.Nudges != nil {
				pending := pendingLoopWake{
					wake:              anchor.WaitTimerFired,
					inform:            anchor.WaitTimerFired,
					leaseID:           armedLeaseID,
					retryTimerSettle:  true,
					leaseLookupFailed: leaseLookupFailed,
					timerReason:       reason,
					timerUntil:        until,
				}
				if armedLeaseID != "" {
					pending.dedupKey = buildWakeDedupKey(sessionID, "", anchor.WaitTimerFired, "", "", armedLeaseID, anchor.Envelope{})
				}
				l.Nudges.deferForReadRetry(wakeCtx, sessionID, pending, settleErr)
			}
			return
		}
		if !shouldWake || wakeCtx.Err() != nil {
			return
		}
		loopLogSleep(sessionID, "timer_fire", reason, until)
		_ = l.Nudges.Nudge(wakeCtx, sessionID, anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	})
}

func (l *Waits) settleExpiredTimer(ctx context.Context, sessionID, armedLeaseID string, leaseLookupFailed bool, timerUntil time.Time) (bool, error) {
	armedLeaseID = strings.TrimSpace(armedLeaseID)
	store := l.Subscriptions.durableWaitStore()
	if armedLeaseID == "" {
		if !leaseLookupFailed || store == nil {
			return true, nil
		}
		lease, active, readErr := store.ForSession(ctx, sessionID)
		if readErr != nil {
			return false, readErr
		}
		if !active {
			if !timerUntil.IsZero() {
				settled, settledErr := store.HasSettledWithDeadline(ctx, sessionID, timerUntil)
				if settledErr != nil {
					return false, settledErr
				}
				if settled {
					return false, nil
				}
			}
			return true, nil
		}
		if timerUntil.IsZero() || !lease.Deadline.Equal(timerUntil) {
			return false, nil
		}
		armedLeaseID = strings.TrimSpace(lease.ID)
		if armedLeaseID == "" {
			return true, nil
		}
	}
	// Only interrupt a parked program or settle a durable lease owned by this timer.
	res, intErr := l.Subscriptions.interruptParkedProgramForLease(ctx, sessionID, armedLeaseID, true, true)
	if intErr != nil {
		return false, intErr
	}
	if res == parkAcceptSettled {
		return true, nil
	}
	if res == parkAcceptDeferred {
		return false, nil
	}
	if store == nil {
		return true, nil
	}
	lease, active, readErr := store.ForSession(ctx, sessionID)
	if readErr != nil {
		return false, readErr
	}
	if !active || strings.TrimSpace(lease.ID) != armedLeaseID {
		return false, nil
	}
	winner := awaitstore.Condition{Kind: string(WaitTriggerTimer), Outcome: awaitstore.OutcomeTimedOut}
	won, settleErr := store.SettleLease(ctx, lease.ID, "timed_out", winner)
	if settleErr != nil {
		return false, settleErr
	}
	if !won {
		return false, nil
	}
	l.Subscriptions.settleRefreshLease(lease)
	l.Deliveries.rememberWaitWinner(ctx, sessionID, lease.ProjectID, lease.ID, winner)
	return true, nil
}
