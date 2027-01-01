package loopwake

import (
	"context"
	"slices"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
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
	leaseUnread := false
	if leaseID == "" {
		if store := l.Subscriptions.durableWaitStore(); store != nil {
			lease, active, err := store.ForSession(ctx, sessionID)
			if err != nil {
				// A parked program knows its own wait.
				leaseID = l.Subscriptions.parkedLeaseID(sessionID)
				leaseUnread = leaseID == ""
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
	waitTriggers := st.waitTriggers
	processHandles := st.processHandles
	refusalHandles := st.refusalHandles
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
		l.armSleepTimerLocked(st, wakeCtx, sessionID, arm.reason, leaseUnread)
	}
	st.mu.Unlock()
	if leaseID != "" {
		checkUntoldProcessRefusals(wakeCtx, l.loopDeps().CheckProcessRefusals, sessionID, waitTriggers, processHandles, refusalHandles)
	}
}

func checkUntoldProcessRefusals(
	ctx context.Context,
	check func(ctx context.Context, sessionID string, handles []string, anyProcess bool),
	sessionID string,
	triggers []WaitTrigger,
	processHandles []string,
	refusalHandles []string,
) {
	if check == nil {
		return
	}
	if handles, anyProcess := awaitedProcesses(triggers, processHandles, refusalHandles); len(handles) > 0 || anyProcess {
		check(ctx, sessionID, handles, anyProcess)
	}
}

// awaitedProcesses are the jobs a wait is for or watches, or any job.
func awaitedProcesses(triggers []WaitTrigger, processHandles, refusalHandles []string) (handles []string, anyProcess bool) {
	subscribesProcess := waitSubscribesProcessDone(triggers)
	anyProcess = subscribesProcess && len(processHandles) == 0
	if subscribesProcess {
		handles = append(handles, processHandles...)
	}
	for _, h := range refusalHandles {
		if !slices.Contains(handles, h) {
			handles = append(handles, h)
		}
	}
	return handles, anyProcess
}

func (l *Waits) armSleepTimerLocked(st *sessionSleep, wakeCtx context.Context, sessionID, reason string, leaseUnread bool) {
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
		handles, anyProcess := awaitedProcesses(st.waitTriggers, st.processHandles, st.refusalHandles)
		st.timer = nil
		st.timerGeneration++
		// The deadline also retires the activity lease.
		expired, hadLease := closeWaitLeaseLocked(st, sessionID)
		st.mu.Unlock()
		if hadLease {
			l.publishWaitLease(wakeCtx, expired)
		}
		l.expire(wakeCtx, sessionID, expiredSleep{leaseID: armedLeaseID, leaseUnread: leaseUnread, until: until, reason: reason, processes: handles, anyProcess: anyProcess})
	})
}

// expiredSleep is a sleep whose deadline has passed.
type expiredSleep struct {
	// leaseID names the wait the sleep was armed for, if there was one.
	leaseID string
	// leaseUnread holds if the store could not say which wait that was.
	leaseUnread bool
	until       time.Time
	reason      string
	// processes are the jobs the sleep was for; anyProcess holds for a sleep that
	// any of them ends.
	processes  []string
	anyProcess bool
}

// expire ends the wait of an expired sleep, never a newer one, and wakes the
// session. A wait that ended otherwise has its own wake.
func (l *Waits) expire(ctx context.Context, sessionID string, sleep expiredSleep) {
	wake := func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		loopLogSleep(sessionID, "timer_fire", sleep.reason, sleep.until)
		_ = l.Nudges.Nudge(ctx, sessionID, anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
	}
	store := l.Subscriptions.durableWaitStore()
	if store == nil || sleep.leaseID == "" && !sleep.leaseUnread {
		wake(ctx)
		return
	}
	// A program parked on this wait stops, and the wake's turn receives its result.
	switch l.Subscriptions.interruptParkedProgramForLease(ctx, sessionID, sleep.leaseID) {
	case parkEnded:
		wake(ctx)
		return
	case parkDeferred:
		l.Nudges.hold(sessionID, &pendingLoopWake{wake: anchor.WaitTimerFired, inform: anchor.WaitTimerFired}, true)
		return
	case parkIgnored:
	}
	unrecorded := false
	winner := awaitstore.Condition{Kind: string(WaitTriggerTimer), Outcome: awaitstore.OutcomeTimedOut}
	if refused := l.loopDeps().RefusedWhileRunning; refused != nil && (len(sleep.processes) > 0 || sleep.anyProcess) {
		winner.Report = refused(sessionID, sleep.processes, sleep.anyProcess)
	}
	l.Subscriptions.end(ctx, &waitEnding{
		lease: awaitstore.Lease{SessionID: sessionID}, status: "timed_out", winner: winner,
		find: func(ctx context.Context) (awaitstore.Lease, bool, error) {
			lease, armed, err := store.ForSession(ctx, sessionID)
			switch {
			case err != nil:
				return awaitstore.Lease{}, false, err
			case !sleep.leaseUnread:
				return lease, armed && lease.ID == sleep.leaseID, nil
			case armed:
				return lease, lease.Deadline.Equal(sleep.until), nil
			}
			// Nothing is armed: the wait ended, or it was never stored.
			settled, err := store.HasSettledWithDeadline(ctx, sessionID, sleep.until)
			unrecorded = !settled
			return awaitstore.Lease{}, false, err
		},
		settled: func(ctx context.Context, answer waitAnswer) {
			if answer.won {
				l.Subscriptions.settleRefreshLease(answer.lease)
				l.Deliveries.rememberWaitWinner(ctx, sessionID, answer.lease.ProjectID, answer.lease.ID, winner)
			}
			if answer.won || unrecorded {
				wake(ctx)
			}
		},
	})
}
