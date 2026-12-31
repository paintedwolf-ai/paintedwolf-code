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
	l.sleep.mu.Lock()
	if ctx.Err() != nil {
		l.sleep.mu.Unlock()
		return
	}
	triggers := arm.triggers
	if triggers == nil {
		triggers = DefaultCoordinatorWaitTriggers(l.Subscriptions.overlayMayBeDue(ctx, sessionID))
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
	st.leaseID = strings.TrimSpace(arm.leaseID)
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
	l.armSleepTimerLocked(st, wakeCtx, sessionID, arm.reason)
	st.mu.Unlock()
	l.sleep.mu.Unlock()

	if hadLease {
		l.publishWaitLease(ctx, closed)
	}
	if opened.ActivityID != "" {
		l.publishWaitLease(ctx, opened)
	}
}
func (l *Waits) armSleepTimerLocked(st *sessionSleep, wakeCtx context.Context, sessionID, reason string) {
	if _, ok := waitTriggerSet(st.waitTriggers)[WaitTriggerTimer]; !ok {
		st.timer = nil
		return
	}
	remaining := time.Until(st.until)
	if remaining <= 0 {
		remaining = time.Millisecond
	}
	generation := st.timerGeneration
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
		// A parked program in this session stops; this wake's turn receives its result.
		l.Subscriptions.interruptParkedProgram(wakeCtx, sessionID, true)
		if hadLease {
			l.publishWaitLease(wakeCtx, expired)
		}
		winner := awaitstore.Condition{Kind: string(WaitTriggerTimer), Outcome: awaitstore.OutcomeTimedOut}
		l.Subscriptions.end(wakeCtx, &waitEnding{
			lease: awaitstore.Lease{SessionID: sessionID}, status: "timed_out", winner: winner,
			settled: func(ctx context.Context, answer waitAnswer) {
				if answer.won {
					l.Subscriptions.settleRefreshLease(answer.lease)
					l.Deliveries.rememberWaitWinner(ctx, sessionID, answer.lease.ProjectID, answer.lease.ID, winner)
				}
				if ctx.Err() != nil {
					return
				}
				loopLogSleep(sessionID, "timer_fire", reason, until)
				_ = l.Nudges.Nudge(ctx, sessionID, anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
			},
		})
	})
}
