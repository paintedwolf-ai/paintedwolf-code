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
	idleArmHook   func(phase string)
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
	l.setExplicitlyStopped(sessionID, false)
	l.interruptSleep(ctx, sessionID, "user prompt", api.WakeReasonPromptInterrupted, true)
}
func (l *Waits) StopSleep(ctx context.Context, sessionID string) {
	l.setExplicitlyStopped(sessionID, true)
	l.interruptSleep(ctx, sessionID, "session stop", api.WakeReasonUserStopped, true)
}

// RewindSleep drops the waits a rewind removed from the chat. Their calls are
// gone, so no turn receives a result of theirs; the rewind itself ended them in
// the store.
func (l *Waits) RewindSleep(ctx context.Context, sessionID string) {
	l.setExplicitlyStopped(sessionID, false)
	l.interruptSleep(ctx, sessionID, "session rewind", api.WakeReasonRewound, false)
	l.Deliveries.forgetEndedWaits(sessionID)
}

func (l *Waits) setExplicitlyStopped(sessionID string, stopped bool) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	st.explicitlyStopped = stopped
	st.mu.Unlock()
}
func (l *Waits) interruptSleep(ctx context.Context, sessionID, cause string, wakeReason api.WakeReason, deliver bool) {
	if cr := l.cacheRefreshManager(); cr != nil {
		cr.CancelSession(strings.TrimSpace(sessionID))
	}
	l.Subscriptions.interruptParkedProgram(ctx, sessionID, deliver)
	l.Subscriptions.retireWaits(ctx, sessionID, "interrupted", cause)
	if deliver {
		l.Deliveries.stopWinner(ctx, strings.TrimSpace(sessionID), wakeReason)
	} else {
		l.Deliveries.closeWinner(ctx, strings.TrimSpace(sessionID), wakeReason)
	}
	l.BreakSleep(ctx, sessionID, cause, false)
	l.Nudges.ClearPending(sessionID, wakeReason)
}
func (l *Waits) EnterSleep(ctx context.Context, sessionID string, until time.Time, reason string, triggers []WaitTrigger, processHandles []string, mover SleepMover, kind SleepHoldKind) {
	l.enterSleep(ctx, sessionID, sleepArm{until: until, reason: reason, triggers: triggers, processHandles: processHandles, mover: mover, holdKind: kind})
}
func (l *Waits) MarkWaitCalled(sessionID string) {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	st.waitThisTurn = true
	st.mu.Unlock()
}
func (l *Waits) parkForActiveHold(ctx context.Context, sessionID string) bool {
	return l.parkForActiveHoldWithMeta(ctx, sessionID, "", "")
}
func (l *Waits) parkForActiveHoldWithMeta(ctx context.Context, sessionID string, origin TurnOrigin, turnID string) bool {
	if l == nil {
		return false
	}
	if l.Facts.sessionHasPendingUserInput(ctx, sessionID) {
		l.parkForPendingUserInputWithMeta(ctx, sessionID, "pending user ask", origin, turnID)
		return true
	}
	maxSleep := l.nowUTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep())
	overlayPromoteDue := l.Subscriptions.overlayMayBeDue(ctx, sessionID)
	if l.Facts.sessionHumanApprovalAwaiting(ctx, sessionID) {
		l.enterSleep(ctx, sessionID, sleepArm{
			until:    maxSleep,
			reason:   "awaiting human approval",
			triggers: AwaitUserWaitTriggers(overlayPromoteDue),
			mover:    SleepMoverUser,
			holdKind: SleepHoldHumanApproval,
			origin:   origin,
			trigger:  "human_approval",
			turnID:   turnID,
		})
		return true
	}
	// The host observer owns this phase's wake.
	if l.Facts.sessionHostObligationHeld(ctx, sessionID) {
		l.enterSleep(ctx, sessionID, sleepArm{
			until:    maxSleep,
			reason:   l.Facts.hostObligationParkReason(ctx, sessionID),
			triggers: HostObligationWaitTriggers(overlayPromoteDue),
			mover:    SleepMoverHost,
			holdKind: SleepHoldHostObligation,
			origin:   origin,
			trigger:  "host_obligation",
			turnID:   turnID,
		})
		return true
	}
	return false
}

// BreakSleep clears the runtime sleep projection for a session.
func (l *Waits) BreakSleep(ctx context.Context, sessionID, reason string, preserveDeadline bool) {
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
	if st.armed {
		st.brokenArm = st.armLocked()
	}
	st.armed = false
	st.until = time.Time{}
	st.reason = ""
	st.holdKind = SleepHoldNone
	st.origin = ""
	st.trigger = ""
	st.leaseID = ""
	st.turnID = ""
	st.observedGen = 0
	st.hasObservedGen = false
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
	return sleepArmedLocked(st, l.nowUTC())
}

// HasInterruptedWait reports whether sessionID has an unconsumed interrupted
// wait deadline that wait(resume=true) can legitimately resume.
func (l *Waits) HasInterruptedWait(sessionID string) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.interruptedUntil.IsZero() && st.interruptedUntil.After(time.Now().UTC())
}
func (l *Waits) clearCompletedWorkflowWait(ctx context.Context, sessionID string) {
	l.BreakSleep(ctx, sessionID, "workflow_complete", false)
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
	if len(state.conditions) > 0 {
		subscription.Conditions = cloneConditions(state.conditions)
	} else {
		subscription.Conditions = conditionsFromTriggers(subscription.Triggers, subscription.ProcessHandles, subscription.WorkerHandles)
	}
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
	if conditions := l.sleep.activeConditions(sessionID); len(conditions) > 0 {
		return conditionsMatchHandle(conditions, WaitTriggerProcessDone, handle)
	}
	triggers := l.Triggers(sessionID)
	if !waitSubscribesProcessDone(triggers) {
		return false
	}
	return handleMatches(l.ActiveProcessHandles(sessionID), handle)
}

// sleepsUnstored reports whether the session sleeps without a stored wait.
func (l *Waits) sleepsUnstored(sessionID string) bool {
	if !l.IsSleeping(sessionID) {
		return false
	}
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.leaseID == ""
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
	arm, ok := l.continuedSleepArm(sessionID)
	if !ok {
		return
	}
	arm.until, _ = l.ResolveWaitUntil(ctx, sessionID, true, 0)
	arm.reason = "skip:re-arm"
	l.enterSleep(ctx, sessionID, arm)
}

// dropBrokenArm forgets the hold a wake broke once a turn starts.
func (s *sessionSleeps) dropBrokenArm(sessionID string) {
	value, ok := s.Load(sessionID)
	if !ok {
		return
	}
	st := value.(*sessionSleep)
	st.mu.Lock()
	st.brokenArm = sleepArm{}
	st.mu.Unlock()
}

// continuedSleepArm returns the hold a re-arm continues: the armed sleep, or
// the one a wake just broke. A re-arm keeps every typed hold field.
func (l *Waits) continuedSleepArm(sessionID string) (sleepArm, bool) {
	st := l.sleep.state(sessionID)
	st.mu.Lock()
	defer st.mu.Unlock()
	arm := st.brokenArm
	if st.armed {
		arm = st.armLocked()
	}
	return arm, arm.holdKind != SleepHoldNone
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
	l.parkForPendingUserInputWithMeta(ctx, sessionID, reason, "", "")
}
func (l *Waits) parkForPendingUserInputWithMeta(ctx context.Context, sessionID, reason string, origin TurnOrigin, turnID string) {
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
	until := l.nowUTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep())
	// The timer bounds the park; user input ends it.
	l.enterSleep(ctx, sessionID, sleepArm{
		until:    until,
		reason:   reason,
		triggers: []WaitTrigger{WaitTriggerTimer},
		mover:    SleepMoverUser,
		holdKind: SleepHoldPendingAsk,
		origin:   origin,
		trigger:  "pending_ask",
		turnID:   turnID,
	})
}
func (l *Waits) ParkForHostObligation(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || !l.Facts.sessionHostObligationHeld(ctx, sessionID) {
		return
	}
	overlayPromoteDue := l.Subscriptions.overlayMayBeDue(ctx, sessionID)
	l.enterSleep(ctx, sessionID, sleepArm{
		until:    l.nowUTC().Add(l.Facts.sessionLimits(ctx, sessionID).CoordinatorMaxSleep()),
		reason:   l.Facts.hostObligationParkReason(ctx, sessionID),
		triggers: HostObligationWaitTriggers(overlayPromoteDue),
		mover:    SleepMoverHost,
		holdKind: SleepHoldHostObligation,
		trigger:  "host_obligation",
	})
}
