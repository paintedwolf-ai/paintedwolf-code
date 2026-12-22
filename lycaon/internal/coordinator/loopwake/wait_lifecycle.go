package loopwake

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/workscope"
	"github.com/lycaon/lycaon/pkg/api"
)

type WaitsDeps struct {
	PublishWaitLease func(ctx context.Context, sessionID string, lease WaitLease)
}
type Waits struct {
	depsMu        sync.RWMutex
	deps          WaitsDeps
	cacheRefresh  *cacherefresh.Manager
	sleep         sessionSleeps
	timerWork     workscope.Group
	Policy        *HostWakePolicy
	Nudges        *Nudges
	Facts         *SessionFacts
	Deliveries    *WaitDeliveries
	Subscriptions *WaitSubscriptions
	Cycles        *WorkerCycles
}

func (l *Waits) setDeps(deps WaitsDeps) { l.depsMu.Lock(); l.deps = deps; l.depsMu.Unlock() }
func (l *Waits) SetCacheRefresh(mgr *cacherefresh.Manager) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.cacheRefresh = mgr
	l.depsMu.Unlock()
}
func (l *Waits) cacheRefreshManager() *cacherefresh.Manager {
	if l == nil {
		return nil
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.cacheRefresh
}
func (l *Waits) loopDeps() WaitsDeps {
	if l == nil {
		return WaitsDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}

// InterruptSleep ends the session's wait for a turn that supersedes it. A
// parked program stops at its waiting statement, and the turn receives its
// result.
func (l *Waits) InterruptSleep(ctx context.Context, sessionID string) {
	l.interruptSleep(ctx, sessionID, "user prompt")
}
func (l *Waits) StopSleep(ctx context.Context, sessionID string) {
	l.interruptSleep(ctx, sessionID, "session stop")
}
func (l *Waits) RewindSleep(ctx context.Context, sessionID string) {
	l.interruptSleep(ctx, sessionID, "session rewind")
}
func (l *Waits) interruptSleep(ctx context.Context, sessionID, cause string) {
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.CancelSession(strings.TrimSpace(sessionID))
	}
	l.Subscriptions.interruptParkedProgram(ctx, sessionID, true)
	l.Subscriptions.interruptUnownedLeases(ctx, sessionID, "interrupted", cause)
	l.Deliveries.closeWinner(ctx, strings.TrimSpace(sessionID), api.WakeReasonPromptInterrupted)
	l.breakSleep(ctx, sessionID, cause, false)
	l.Nudges.ClearPending(sessionID, api.WakeReasonPromptInterrupted)
}
func (l *Waits) EnterSleep(ctx context.Context, sessionID string, until time.Time, reason string, triggers []WaitTrigger, processHandles []string, mover SleepMover) {
	l.enterSleep(ctx, sessionID, sleepArm{until: until, reason: reason, triggers: triggers, processHandles: processHandles, mover: mover})
}
func (l *Waits) MarkWaitCalled(sessionID string) {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	st.waitThisTurn = true
	st.mu.Unlock()
}
func (l *Waits) parkForActiveHold(ctx context.Context, sessionID string) bool {
	if l == nil {
		return false
	}
	if l.Facts.sessionHasPendingUserInput(ctx, sessionID) {
		l.ParkForPendingUserInput(ctx, sessionID, "pending user ask")
		return true
	}
	maxSleep := time.Now().UTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep())
	overlayPromoteDue := l.Subscriptions.overlayPromoteDue(ctx, sessionID)
	if l.Facts.sessionHumanApprovalAwaiting(ctx, sessionID) {
		l.EnterSleep(
			ctx,
			sessionID,
			maxSleep,
			"awaiting human approval",
			AwaitUserWaitTriggers(overlayPromoteDue),
			nil,
			SleepMoverUser,
		)
		return true
	}
	// The host observer owns this phase's wake.
	if l.Facts.sessionHostObligationHeld(ctx, sessionID) {
		l.EnterSleep(
			ctx,
			sessionID,
			maxSleep,
			l.Facts.hostObligationParkReason(ctx, sessionID),
			HostObligationWaitTriggers(overlayPromoteDue),
			nil,
			SleepMoverHost,
		)
		return true
	}
	return false
}
func (l *Waits) OnTurnComplete(ctx context.Context, sessionID string, hostTurn bool) UserTurnContinuation {
	if l == nil {
		return UserTurnSettled
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	waited := st.waitThisTurn
	st.waitThisTurn = false
	st.mu.Unlock()
	if waited {
		loopLogSleep(sessionID, "turn_complete_wait", "wait() called", time.Time{})
		return UserTurnContinues
	}
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.CancelSession(strings.TrimSpace(sessionID))
	}
	if l.parkForActiveHold(ctx, sessionID) {
		return UserTurnContinues
	}
	cycleIdle := l.Cycles.WorkerCycleIsIdle(ctx, sessionID)
	// Unmet phase obligations re-arm a workflow wake instead of the awaiting-user park.
	if cycleIdle && l.Facts.workflowObligationsOpen(ctx, sessionID) {
		overlayPromoteDue := l.Subscriptions.overlayPromoteDue(ctx, sessionID)
		l.EnterSleep(
			ctx,
			sessionID,
			time.Now().UTC().Add(defaultWorkflowObligationInterval),
			"workflow obligations open",
			WorkflowObligationWaitTriggers(overlayPromoteDue),
			nil,
			SleepMoverHost,
		)
		return UserTurnContinues
	}
	if hostTurn && cycleIdle {
		overlayPromoteDue := l.Subscriptions.overlayPromoteDue(ctx, sessionID)
		l.EnterSleep(
			ctx,
			sessionID,
			time.Now().UTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep()),
			"awaiting user after idle host turn",
			AwaitUserWaitTriggers(overlayPromoteDue),
			nil,
			SleepMoverUser,
		)
		return UserTurnSettled
	}
	if hostTurn {
		loopLogSleep(sessionID, "turn_complete_no_park", "host turn without wait()", time.Time{})
	}
	if !cycleIdle {
		return UserTurnContinues
	}
	return UserTurnSettled
}
func (l *Waits) breakSleep(ctx context.Context, sessionID, reason string, preserveDeadline bool) {
	if l == nil {
		return
	}
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.CancelSession(strings.TrimSpace(sessionID))
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	cancelSleepTimerLocked(st)
	if !st.until.IsZero() {
		loopLogSleep(sessionID, "break", reason, st.until)
	}
	if !preserveDeadline {
		st.interruptedUntil = time.Time{}
	} else if !st.until.IsZero() && st.until.After(time.Now().UTC()) {
		st.interruptedUntil = st.until.UTC()
	}
	st.armed = false
	st.until = time.Time{}
	st.reason = ""
	closed, hadLease := closeWaitLeaseLocked(st, sessionID)
	st.mu.Unlock()
	if hadLease {
		l.publishWaitLease(ctx, closed)
	}
}
func (l *Waits) ResolveWaitUntil(ctx context.Context, sessionID string, resume bool, requested time.Duration) (until time.Time, resumed bool) {
	now := time.Now().UTC()
	if !resume {
		return now.Add(l.Facts.capSleepDuration(ctx, sessionID, requested)), false
	}
	if requested <= 0 {
		requested = defaultCoordinatorWaitInterval
		if l != nil && l.activeUntilComplete(sessionID) {
			requested = MaxWaitSeconds * time.Second
		}
	}
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return now.Add(l.Facts.capSleepDuration(ctx, sessionID, requested)), false
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	interrupted := st.interruptedUntil
	if interrupted.IsZero() && st.armed {
		interrupted = st.until
	}
	st.interruptedUntil = time.Time{}
	st.mu.Unlock()
	if !interrupted.IsZero() && interrupted.After(now) {
		return interrupted, true
	}
	return now.Add(l.Facts.capSleepDuration(ctx, sessionID, requested)), false
}
func (l *Waits) IsSleeping(sessionID string) bool {
	if l == nil {
		return false
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return sleepArmedLocked(st, time.Now())
}
func (l *Waits) clearCompletedWorkflowWait(ctx context.Context, sessionID string) {
	l.breakSleep(ctx, sessionID, "workflow_complete", false)
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	st.waitThisTurn = false
	st.mu.Unlock()
}
func (l *Waits) DisarmTimerBackstop(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	cancelSleepTimerLocked(st)
	if len(st.waitTriggers) == 0 {
		st.mu.Unlock()
		return
	}
	var kept []WaitTrigger
	for _, t := range st.waitTriggers {
		if t == WaitTriggerTimer {
			continue
		}
		kept = append(kept, t)
	}
	st.waitTriggers = kept
	var closed WaitLease
	var hadLease bool
	if len(kept) == 0 {
		st.armed = false
		st.until = time.Time{}
		st.reason = ""
		closed, hadLease = closeWaitLeaseLocked(st, sessionID)
	}
	st.mu.Unlock()
	if hadLease {
		l.publishWaitLease(ctx, closed)
	}
}
func (l *Waits) maybeDisarmTimerOnBatchTerminal(ctx context.Context, sessionID string) {
	live := l.Policy.coordinatorBatchState(ctx, sessionID)
	switch live.Phase {
	case batch.PhaseSynthesize, batch.PhaseClosed:
		l.DisarmTimerBackstop(ctx, sessionID)
	}
}
func (l *Waits) disarmTimerOnClosedBatch(ctx context.Context, sessionID string, live batch.State) {
	l.DisarmTimerBackstop(ctx, sessionID)
	l.Policy.dropClosedBatchPendingKicks(ctx, sessionID, live)
}
func (l *Waits) runtimeWaitSubscription(sessionID string) (waitSubscription, bool) {
	value, found := l.sleep.Load(sessionID)
	if !found {
		return waitSubscription{}, false
	}
	state := value.(*sessionSleep)
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.watchHandles) > 0 {
		return waitSubscription{}, false
	}
	if len(state.waitTriggers) == 0 {
		return waitSubscription{}, false
	}
	for _, trigger := range state.waitTriggers {
		// Readiness parameters are retained only in the durable lease.
		if trigger == WaitTriggerHTTPReady || trigger == WaitTriggerPortReady {
			return waitSubscription{}, false
		}
	}
	subscription := waitSubscription{
		UntilComplete:  state.untilComplete,
		Triggers:       append([]WaitTrigger(nil), state.waitTriggers...),
		ProcessHandles: append([]string(nil), state.processHandles...),
		WorkerHandles:  append([]string(nil), state.workerHandles...),
	}
	subscription.Conditions = conditionsFromTriggers(subscription.Triggers, subscription.ProcessHandles, subscription.WorkerHandles)
	return subscription, true
}
func (l *Waits) SessionsSleepingOn(trigger WaitTrigger) []string {
	if l == nil {
		return nil
	}
	now := time.Now()
	var out []string
	l.sleep.Range(func(key, value any) bool {
		sessionID, ok := key.(string)
		if !ok {
			return true
		}
		st, ok := value.(*sessionSleep)
		if !ok || st == nil {
			return true
		}
		st.mu.Lock()
		sleeping := sleepArmedLocked(st, now)
		subscribed := false
		for _, t := range st.waitTriggers {
			if t == trigger {
				subscribed = true
				break
			}
		}
		st.mu.Unlock()
		if sleeping && subscribed {
			out = append(out, sessionID)
		}
		return true
	})
	return out
}
func (l *Waits) SessionSleepingOnProcess(sessionID, handle string) bool {
	if l == nil || !l.IsSleeping(sessionID) {
		return false
	}
	triggers := l.Triggers(sessionID)
	if !waitSubscribesProcessDone(triggers) {
		return false
	}
	return handleMatches(l.ActiveProcessHandles(sessionID), handle)
}

// SessionSleepingOnRefusal reports whether a refusal by handle ends the
// session's wait: a wait on the process, or a watch on it.
func (l *Waits) SessionSleepingOnRefusal(sessionID, handle string) bool {
	if l.SessionSleepingOnProcess(sessionID, handle) {
		return true
	}
	return l.IsSleeping(sessionID) && slices.Contains(l.activeRefusalHandles(sessionID), strings.TrimSpace(handle))
}
func (l *Waits) activeRefusalHandles(sessionID string) []string {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]string(nil), st.refusalHandles...)
}
func (l *Waits) Triggers(sessionID string) []WaitTrigger {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]WaitTrigger(nil), st.waitTriggers...)
}
func (l *Waits) activeSleepMover(sessionID string) SleepMover {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.mover == SleepMoverUser {
		return SleepMoverUser
	}
	return SleepMoverHost
}
func (l *Waits) activeCaller(sessionID string) waitCaller {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.caller
}
func (l *Waits) activeUntilComplete(sessionID string) bool {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.untilComplete
}
func (l *Waits) ActiveProcessHandles(sessionID string) []string {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]string(nil), st.processHandles...)
}
func (l *Waits) activeWorkerHandles(sessionID string) []string {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]string(nil), st.workerHandles...)
}
func (l *Waits) StopSleepTimers() {
	if l == nil {
		return
	}
	l.timerWork.Stop()
	l.sleep.mu.Lock()
	l.sleep.stopTimers()
	l.sleep.mu.Unlock()
}
func (l *Waits) rearmSleepAfterSkip(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	until, _ := l.ResolveWaitUntil(ctx, sessionID, true, 0)
	// A re-arm continues the same wait, so it inherits who ends it and whether completion alone ends it.
	l.enterSleep(ctx, sessionID, sleepArm{
		until: until, untilComplete: l.activeUntilComplete(sessionID), reason: "skip:re-arm",
		triggers: l.Triggers(sessionID), processHandles: l.ActiveProcessHandles(sessionID),
		mover: l.activeSleepMover(sessionID), caller: l.activeCaller(sessionID),
	})
}
func (l *Waits) publishWaitLease(ctx context.Context, lease WaitLease) {
	if l == nil || strings.TrimSpace(lease.ActivityID) == "" {
		return
	}
	publish := l.loopDeps().PublishWaitLease
	if publish == nil {
		return
	}
	publish(ctx, lease.SessionID, lease)
}
func (l *Waits) ParkForPendingUserInput(ctx context.Context, sessionID, reason string) {
	if l == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || !l.Facts.sessionHasPendingUserInput(ctx, sessionID) {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "waiting for user ask"
	}
	until := l.Facts.pendingUserInputWaitDeadline(ctx, sessionID)
	// The timer bounds the park; user input ends it.
	l.EnterSleep(ctx, sessionID, until, reason, []WaitTrigger{WaitTriggerTimer}, nil, SleepMoverUser)
	l.MarkWaitCalled(sessionID)
}
func (l *Waits) ParkForHostObligation(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || !l.Facts.sessionHostObligationHeld(ctx, sessionID) {
		return
	}
	overlayPromoteDue := l.Subscriptions.overlayPromoteDue(ctx, sessionID)
	l.EnterSleep(
		ctx,
		sessionID,
		time.Now().UTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep()),
		l.Facts.hostObligationParkReason(ctx, sessionID),
		HostObligationWaitTriggers(overlayPromoteDue),
		nil,
		SleepMoverHost,
	)
	l.MarkWaitCalled(sessionID)
}
