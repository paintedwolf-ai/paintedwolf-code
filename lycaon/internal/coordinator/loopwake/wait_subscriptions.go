package loopwake

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type WaitSubscriptionsDeps struct {
	GetSession                func(ctx context.Context, sessionID string) (*api.Session, error)
	HostWakeOverlayPromoteDue func(ctx context.Context, sessionID string) bool
	ProcessReport             func(sessionID, handle string) (report string, published bool)
	ObserveProcess            func(sessionID, handle string)
	ProcessRunning            func(sessionID string, handles []string) bool
	ProcessState              func(sessionID, handle string) (known, running bool)
	ProcessSubject            func(sessionID, handle string) string
	ScanCycleOpen             func(ctx context.Context, sessionID string) bool
	WorkerName                func(ctx context.Context, jobID string) string
	ObserveCompletion         func(ctx context.Context, sessionID, jobID string) (workeroutcomes.CompletionObservation, error)
	HasMessage                func(ctx context.Context, sessionID, messageID string) (bool, error)
}
type WaitSubscriptions struct {
	Policy *HostWakePolicy

	depsMu       sync.RWMutex
	deps         WaitSubscriptionsDeps
	waitStore    *awaitstore.Store
	watchStore   *watch.Store
	clockVal     commandprogram.Clock
	cacheRefresh *cacherefresh.Manager
	// parkedPrograms holds each session's parked command call.
	parkedPrograms            sync.Map
	endings                   waitEndings
	lostProgramResult         func(ctx context.Context, sessionID, programID string) (string, error)
	recoveredRecheckBaseDelay time.Duration
	Nudges                    *Nudges
	Facts                     *SessionFacts
	Deliveries                *WaitDeliveries
	Waits                     *Waits
	Cycles                    *WorkerCycles
}

func (l *WaitSubscriptions) setDeps(deps WaitSubscriptionsDeps) {
	l.depsMu.Lock()
	l.deps = deps
	l.depsMu.Unlock()
}
func (l *WaitSubscriptions) loopDeps() WaitSubscriptionsDeps {
	if l == nil {
		return WaitSubscriptionsDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *WaitSubscriptions) SetWaitStore(store *awaitstore.Store) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.waitStore = store
	l.depsMu.Unlock()
}
func (l *WaitSubscriptions) SetClock(c commandprogram.Clock) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.clockVal = c
	l.depsMu.Unlock()
}
func (l *WaitSubscriptions) SetCacheRefresh(mgr *cacherefresh.Manager) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.cacheRefresh = mgr
	l.depsMu.Unlock()
}
func (l *WaitSubscriptions) cacheRefreshManager() *cacherefresh.Manager {
	if l == nil {
		return nil
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.cacheRefresh
}
func (l *WaitSubscriptions) clock() commandprogram.Clock {
	if l == nil {
		return commandprogram.SystemClock()
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	if l.clockVal == nil {
		return commandprogram.SystemClock()
	}
	return l.clockVal
}
func (l *WaitSubscriptions) durableWaitStore() *awaitstore.Store {
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.waitStore
}
func (l *WaitSubscriptions) settleDurableWaitWake(
	ctx context.Context,
	sessionID string,
	pending pendingLoopWake,
) (handled, preserveSleep bool) {
	wake, legID, completingJobID, env := pending.wake, pending.legID, pending.completingJobID, pending.env
	if owed, err := l.checkWorkerCompletion(ctx, sessionID, wake, completingJobID); err != nil {
		l.Nudges.deferForReadRetry(ctx, sessionID, pending, err)
		return true, true
	} else if !owed {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", "")
		return true, true
	}
	store := l.durableWaitStore()
	if store == nil {
		return false, false
	}
	for attempt := range maxGenerationCommitAttempts {
		lease, active, err := store.ForSession(ctx, sessionID)
		if err != nil {
			l.Nudges.deferForReadRetry(ctx, sessionID, pending, err)
			return true, true
		}
		if !active {
			return false, false
		}
		// The durable subscription exists before its sleep projection is armed.
		triggers, processHandles := triggersFromConditions(lease.Conditions)
		proj, hasGen, readErr := l.Cycles.WholeSetWait(ctx, sessionID, completingJobID)
		condition, matched := waitConditionForWake(triggers, waitMatchInput{
			Wake: wake, CompletingJobID: completingJobID, Subject: legID,
			Worker:            l.workerName(ctx, completingJobID, legID),
			ProcessHandles:    processHandles,
			RefusalHandles:    l.Waits.activeRefusalHandles(sessionID),
			WorkerHandles:     workerHandlesFromConditions(lease.Conditions),
			WholeSet:          proj,
			CycleIdle:         proj.Known && proj.Satisfied,
			OverlayPromoteDue: l.OverlayPromoteDue(ctx, sessionID),
			NeedsDecision:     env.HasWorkerDecision(),
		})
		if report := processWakeReport(wake, env); report != "" {
			condition.Report = report
		}
		if condition.Outcome == "" {
			condition.Outcome = awaitstore.OutcomeSatisfied
		}
		if strings.TrimSpace(lease.WorkerJobID) != "" {
			// Only a subscribed event settles a worker-owned wait.
			if !matched {
				pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", lease.ID)
				return true, false
			}
			answer, held := l.end(ctx, &waitEnding{lease: lease, status: "resolved", winner: condition, settled: func(ctx context.Context, answer waitAnswer) {
				if answer.won {
					l.settleRefreshLease(lease)
					l.Waits.breakSleep(ctx, sessionID, string(wake), true)
				}
			}})
			if !held && !answer.won {
				pending.recordLeaseRefusal()
				return true, false
			}
			pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", lease.ID)
			return true, false
		}
		if !matched {
			if readErr != nil && shouldDeferForAllWorkersIdle(triggers, wake, completingJobID) {
				l.Nudges.deferForReadRetry(ctx, sessionID, pending, readErr)
				return true, true
			}
			if _, parksProgram := lease.Program(); parksProgram && l.interruptParkedProgram(ctx, sessionID, true) {
				// The wake proceeds; its turn receives the interrupted program's result.
				return false, false
			}
			// An unrelated wake may be non-actionable, deferred or refused. Keep
			// the original durable deadline and its timer until an actual new
			// wait replaces it, or an admitted user turn explicitly interrupts.
			if wake == anchor.WorkerTaskFinished && !env.HasWorkerDecision() && shouldDeferForAllWorkersIdle(triggers, wake, completingJobID) {
				l.Nudges.deferNudge(ctx, sessionID, pending)
				return true, true
			}
			if isAlwaysWakeInform(pending.inform) || isAlwaysWakeNudge(wake) {
				return false, true
			}
			pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", lease.ID)
			return true, true
		}
		answer, held := l.end(ctx, &waitEnding{
			lease: lease, status: "resolved", winner: condition, guard: generationGuard(sessionID, hasGen, proj, condition),
			settled: func(ctx context.Context, answer waitAnswer) {
				if !answer.won {
					l.raiseAgain(ctx, sessionID, pending, answer)
					return
				}
				l.settleRefreshLease(lease)
				activity := l.Waits.beginWaitDelivery(ctx, sessionID, lease.ToolCallID)
				winner := l.Deliveries.rememberWaitDelivery(ctx, sessionID, lease.ProjectID, lease.ID, condition, activity, pending)
				pending.ticket.Routed(lease.ID, &winner.handoff)
				l.Waits.breakSleep(ctx, sessionID, string(wake), false)
				l.Deliveries.runWaitResumeAsync(ctx, sessionID)
			},
		})
		switch {
		case held:
			pending.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", "")
		case answer.stale:
			if attempt+1 == maxGenerationCommitAttempts {
				l.Nudges.deferForReadRetry(ctx, sessionID, pending, awaitstore.ErrGenerationMismatch)
				return true, true
			}
			continue
		case !answer.won:
			pending.recordLeaseRefusal()
		}
		return true, false
	}
	return false, false
}

// raiseAgain gives back an event whose ending was held and then not taken: the
// wait ended otherwise, or the workers moved on. The event is judged anew.
func (l *WaitSubscriptions) raiseAgain(ctx context.Context, sessionID string, pending pendingLoopWake, answer waitAnswer) {
	if !answer.late {
		return
	}
	finish, open := l.Nudges.lifetimes.enter(sessionID)
	if !open {
		return
	}
	defer finish()
	l.Nudges.deliverNudge(ctx, sessionID, pending)
}

// generationGuard is what an ending read from the state of all workers holds to.
func generationGuard(sessionID string, known bool, proj workeroutcomes.WholeSetProjection, winner awaitstore.Condition) *awaitstore.ParentGenerationGuard {
	if !known || !conditionDependsOnWorkerGeneration(winner) {
		return nil
	}
	return &awaitstore.ParentGenerationGuard{ParentSessionID: sessionID, Expected: proj.Generation}
}

// resolveSubscribedWorkerWait ends the wait that a delivered worker outcome
// answers. The outcome's own wake may be spent by then, and a canceled worker
// raises none, so what cannot be read here is retried here.
func (l *WaitSubscriptions) resolveSubscribedWorkerWait(ctx context.Context, sessionID string, delivered pendingLoopWake) {
	store, jobID := l.durableWaitStore(), delivered.completingJobID
	if store == nil || strings.TrimSpace(jobID) == "" {
		return
	}
	if owed, err := l.completionOwed(ctx, sessionID, jobID); err != nil {
		l.Nudges.deferForReadRetry(ctx, sessionID, delivered, err)
		return
	} else if !owed {
		return
	}
	for range maxGenerationCommitAttempts {
		lease, active, err := store.ForSession(ctx, sessionID)
		if err != nil {
			l.Nudges.deferForReadRetry(ctx, sessionID, delivered, err)
			return
		}
		if !active || lease.WorkerJobID != "" {
			return
		}
		triggers, _ := triggersFromConditions(lease.Conditions)
		proj, hasGen, _ := l.Cycles.WholeSetWait(ctx, sessionID, jobID)
		winner, matched := waitConditionForWake(triggers, waitMatchInput{
			Wake: anchor.WorkerTaskFinished, CompletingJobID: jobID,
			Worker:        l.workerName(ctx, jobID, ""),
			WorkerHandles: workerHandlesFromConditions(lease.Conditions),
			WholeSet:      proj,
			CycleIdle:     proj.Known && proj.Satisfied,
		})
		if !matched {
			return
		}
		if winner.Outcome == "" {
			winner.Outcome = awaitstore.OutcomeSatisfied
		}
		answer, _ := l.end(ctx, &waitEnding{
			lease: lease, status: "resolved", winner: winner, guard: generationGuard(sessionID, hasGen, proj, winner),
			settled: func(ctx context.Context, answer waitAnswer) {
				if answer.won {
					l.resumeResolvedLease(ctx, lease, winner)
					return
				}
				l.raiseAgain(ctx, sessionID, delivered, answer)
			},
		})
		if !answer.stale {
			return
		}
	}
	l.Nudges.deferForReadRetry(ctx, sessionID, delivered, awaitstore.ErrGenerationMismatch)
}
func (l *WaitSubscriptions) processConditionOutcome(ctx context.Context, sessionID string, condition awaitstore.Condition) (awaitstore.Condition, bool) {
	deps := l.loopDeps()
	now := l.clock().Now()
	for _, handle := range condition.Handles {
		known, running := false, false
		if deps.ProcessState != nil {
			known, running = deps.ProcessState(sessionID, handle)
		}
		if known && running {
			awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
				SessionID: sessionID, Handle: handle, Tool: "wait", Phase: "exact_handle_outcome",
				Outcome: string(awaitstore.OutcomeRunning), RecordedAt: now,
			})
			continue
		}
		if !known {
			condition.Handles = []string{handle}
			condition.Outcome = awaitstore.OutcomeUnavailable
			awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
				SessionID: sessionID, Handle: handle, Tool: "wait", Phase: "exact_handle_outcome",
				Outcome: string(awaitstore.OutcomeUnavailable), RecordedAt: now,
			})
			return condition, true
		}
		if deps.ProcessReport != nil {
			report, published := deps.ProcessReport(sessionID, handle)
			if !published {
				l.Waits.WaitReportPending(ctx, sessionID, handle)
				awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
					SessionID: sessionID, Handle: handle, Tool: "wait", Phase: "exact_handle_outcome",
					Outcome: string(awaitstore.OutcomeUnpublished), RecordedAt: now,
				})
				continue
			}
			condition.Report = report
		}
		condition.Handles = []string{handle}
		condition.Outcome = awaitstore.OutcomeSatisfied
		awaitstore.EmitPhaseRecord(ctx, awaitstore.PhaseRecord{
			SessionID: sessionID, Handle: handle, Tool: "wait", Phase: "exact_handle_outcome",
			Outcome: string(awaitstore.OutcomeSatisfied), RecordedAt: now,
		})
		return condition, true
	}
	return awaitstore.Condition{}, false
}
func (l *WaitSubscriptions) scanCycleOpen(ctx context.Context, sessionID string) bool {
	if l == nil {
		return false
	}
	deps := l.loopDeps()
	if deps.ScanCycleOpen == nil {
		return false
	}
	return deps.ScanCycleOpen(ctx, sessionID)
}
func (l *WaitSubscriptions) processCycleOpen(sessionID string, handles []string) bool {
	if l == nil {
		return false
	}
	deps := l.loopDeps()
	if deps.ProcessRunning == nil {
		return false
	}
	return deps.ProcessRunning(sessionID, handles)
}

// workerName names the worker a wake's job belongs to.
func (l *WaitSubscriptions) workerName(ctx context.Context, completingJobID, _ string) string {
	deps := l.loopDeps()
	if deps.WorkerName == nil {
		return ""
	}
	job := strings.TrimSpace(completingJobID)
	if job == "" {
		return ""
	}
	return deps.WorkerName(ctx, job)
}

func (l *WaitSubscriptions) OverlayPromoteDue(ctx context.Context, sessionID string) bool {
	return l.overlayPromoteDue(ctx, sessionID)
}

func (l *WaitSubscriptions) overlayPromoteDue(ctx context.Context, sessionID string) bool {
	deps := l.loopDeps()
	if deps.HostWakeOverlayPromoteDue == nil {
		return false
	}
	return deps.HostWakeOverlayPromoteDue(ctx, sessionID)
}
func (l *WaitSubscriptions) waitWakeAccepted(
	ctx context.Context,
	sessionID string,
	wake, inform anchor.ID,
	legID string,
	completingJobID string,
	env anchor.Envelope,
) bool {
	if isAlwaysWakeInform(inform) || isAlwaysWakeNudge(wake) {
		return true
	}
	if !l.Waits.IsSleeping(sessionID) {
		return true
	}
	triggers := l.Waits.Triggers(sessionID)
	proj, _, _ := l.Cycles.WholeSetWait(ctx, sessionID, completingJobID)
	in := waitMatchInput{
		Wake:              wake,
		CompletingJobID:   completingJobID,
		Subject:           legID,
		Worker:            l.workerName(ctx, completingJobID, legID),
		ProcessHandles:    l.Waits.ActiveProcessHandles(sessionID),
		RefusalHandles:    l.Waits.activeRefusalHandles(sessionID),
		WorkerHandles:     l.Waits.activeWorkerHandles(sessionID),
		WholeSet:          proj,
		CycleIdle:         proj.Known && proj.Satisfied,
		OverlayPromoteDue: l.OverlayPromoteDue(ctx, sessionID),
		NeedsDecision:     env.HasWorkerDecision(),
		CompletionNotOwed: !l.completionAdmittedNow(ctx, sessionID, wake, completingJobID),
	}
	return waitEventMatches(triggers, in)
}
func (l *WaitSubscriptions) matchesActiveWait(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	if !l.Waits.IsSleeping(sessionID) {
		return false
	}
	proj, _, _ := l.Cycles.WholeSetWait(ctx, sessionID, pending.completingJobID)
	_, matched := waitConditionForWake(l.Waits.Triggers(sessionID), waitMatchInput{
		Wake: pending.wake, CompletingJobID: pending.completingJobID, Subject: pending.legID,
		Worker:         l.workerName(ctx, pending.completingJobID, pending.legID),
		ProcessHandles: l.Waits.ActiveProcessHandles(sessionID), WorkerHandles: l.Waits.activeWorkerHandles(sessionID),
		RefusalHandles:    l.Waits.activeRefusalHandles(sessionID),
		WholeSet:          proj,
		CycleIdle:         proj.Known && proj.Satisfied,
		OverlayPromoteDue: l.OverlayPromoteDue(ctx, sessionID), NeedsDecision: pending.env.HasWorkerDecision(),
		CompletionNotOwed: !l.completionAdmittedNow(ctx, sessionID, pending.wake, pending.completingJobID),
	})
	return matched
}

func (l *WaitSubscriptions) completionAdmittedNow(ctx context.Context, sessionID string, wake anchor.ID, completingJobID string) bool {
	owed, err := l.checkWorkerCompletion(ctx, sessionID, wake, completingJobID)
	return err == nil && owed
}
func isOwedParentWorkerWake(wake anchor.ID, completingJobID string) bool {
	if strings.TrimSpace(completingJobID) != "" {
		return true
	}
	switch wake {
	case anchor.WorkerTaskFinished, anchor.LegFinished, anchor.WorkerRoundNotice, anchor.WorkerPrerequisiteBlocked, anchor.WorkerMessageReceived:
		return true
	default:
		return false
	}
}

func holdReasonForKind(kind SleepHoldKind) api.WakeReason {
	switch kind {
	case SleepHoldPendingAsk:
		return api.WakeReasonPendingUserInput
	case SleepHoldHumanApproval:
		return api.WakeReasonHumanApprovalAwaiting
	case SleepHoldHostObligation:
		return api.WakeReasonHostObligationHeld
	default:
		return api.WakeReasonActiveHold
	}
}

func (l *WaitSubscriptions) routeWaitWake(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	wake, inform, legID, completingJobID, env := pending.wake, pending.inform, pending.legID, pending.completingJobID, pending.env
	if l.resumePendingWait(ctx, sessionID, pending) {
		return true
	}
	// A stale idle-after-host sleep must yield immediately to an owed parent
	// worker result so the coordinator reaches an ordinary decision without
	// user input. Genuine asks, approvals, host obligations, and active durable
	// leases never classify as stale idle-after-host.
	if isOwedParentWorkerWake(wake, completingJobID) {
		stale, err := l.Waits.isStaleIdleAfterHostSleep(ctx, sessionID)
		if err != nil {
			l.Nudges.deferForReadRetry(ctx, sessionID, pending, err)
			return true
		}
		if stale && l.completionAdmittedNow(ctx, sessionID, wake, completingJobID) {
			l.Waits.breakSleep(ctx, sessionID, "stale_idle_yield:"+string(wake), false)
			return false
		}
	}
	triggers := l.Waits.Triggers(sessionID)
	if !l.waitWakeAccepted(ctx, sessionID, wake, inform, legID, completingJobID, env) {
		if shouldDeferForAllWorkersIdle(triggers, wake, completingJobID) {
			proj, _, readErr := l.Cycles.WholeSetWait(ctx, sessionID, completingJobID)
			if readErr != nil || !proj.Known {
				l.Nudges.deferForReadRetry(ctx, sessionID, pending, readErr)
				return true
			}
			if !proj.Satisfied {
				l.Nudges.deferNudge(ctx, sessionID, pending)
				return true
			}
		}
		if holdKind := l.Waits.activeGenuineHoldKind(ctx, sessionID); holdKind != SleepHoldNone && isOwedParentWorkerWake(wake, completingJobID) {
			l.Nudges.holdWakeUntilRelease(ctx, sessionID, pending, holdReasonForKind(holdKind))
			return true
		}
		pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", "")
		return true
	}
	if l.Waits.IsSleeping(sessionID) || alwaysBreaksSleep(wake, completingJobID) {
		handled, preserveSleep := l.settleDurableWaitWake(ctx, sessionID, pending)
		if handled {
			return true
		}
		if !preserveSleep {
			l.Waits.breakSleep(ctx, sessionID, string(wake), true)
		}
	}
	return false
}
func (l *WaitSubscriptions) resumePendingWait(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	l.Deliveries.deliveryMu.Lock()
	winner, ready := l.Deliveries.waitWinner(sessionID)
	if ready && winner.claims != nil {
		pending.addClaim(winner.claims)
	}
	l.Deliveries.deliveryMu.Unlock()
	if !ready {
		return false
	}
	pending.ticket.Routed(winner.LeaseID, &winner.handoff)
	l.Waits.breakSleep(ctx, sessionID, string(pending.wake), false)
	l.Deliveries.runWaitResumeAsync(ctx, sessionID)
	return true
}
func (l *WaitSubscriptions) CloseCompletedWorkflowWait(ctx context.Context, sessionID string) (bool, error) {
	deps := l.Cycles.loopDeps()
	if deps.GetSession == nil {
		return false, fmt.Errorf("session lookup not configured")
	}
	sess, err := deps.GetSession(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if sess == nil {
		return false, fmt.Errorf("session %q not found", sessionID)
	}
	proj, _, err := l.Cycles.WholeSetWait(ctx, sessionID, "")
	if err != nil || !proj.Known || !proj.Satisfied {
		return false, err
	}
	if l.Facts.sessionHasPendingUserInput(ctx, sessionID) {
		return false, nil
	}
	if store := l.durableWaitStore(); store != nil {
		_, armed, err := store.ForSession(ctx, sessionID)
		if err != nil || armed {
			return false, err
		}
	}
	l.Waits.clearCompletedWorkflowWait(ctx, sessionID)
	return true, nil
}
