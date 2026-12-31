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
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type WaitSubscriptionsDeps struct {
	GetSession                func(ctx context.Context, sessionID string) (*api.Session, error)
	HostWakeOverlayPromoteDue func(ctx context.Context, sessionID string) (bool, error)
	ProcessReport             func(sessionID, handle string) (report string, published bool)
	ObserveProcess            func(sessionID, handle string)
	ProcessRunning            func(sessionID string, handles []string) bool
	ProcessState              func(sessionID, handle string) (known, running bool)
	ProcessSubject            func(sessionID, handle string) string
	ProcessEndedSince         func(ctx context.Context, sessionID string, since time.Time) (handle, report string, ended bool, err error)
	ScanCycleOpen             func(ctx context.Context, sessionID string) bool
	WorkerName                func(ctx context.Context, jobID string) (string, error)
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
	parkedPrograms    sync.Map
	endings           waitEndings
	lostProgramResult func(ctx context.Context, sessionID, programID string) (tools.ProgramReceipt, error)
	Nudges            *Nudges
	Facts             *SessionFacts
	Deliveries        *WaitDeliveries
	Waits             *Waits
	Cycles            *WorkerCycles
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
	wake, completingJobID, env := pending.wake, pending.completingJobID, pending.env
	if owed, err := l.checkWorkerCompletion(ctx, sessionID, wake, completingJobID); err != nil {
		l.Nudges.holdUnread(ctx, sessionID, pending, err)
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
		lease, active, err := l.sessionWait(ctx, sessionID)
		if err != nil {
			l.Nudges.holdUnread(ctx, sessionID, pending, err)
			return true, true
		}
		if !active {
			return false, false
		}
		// The durable subscription exists before its sleep projection is armed.
		triggers, processHandles := triggersFromConditions(lease.Conditions)
		in := l.matchInput(ctx, sessionID, pending)
		in.Conditions = lease.Conditions
		in.ProcessHandles, in.WorkerHandles = processHandles, workerHandlesFromConditions(lease.Conditions)
		in.RefusalHandles = l.Waits.activeRefusalHandles(sessionID)
		condition, matched := waitConditionForWake(triggers, in)
		if in.undecided(triggers, matched) {
			l.Nudges.holdUnread(ctx, sessionID, pending, in.unread)
			return true, true
		}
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
					l.Waits.BreakSleep(ctx, sessionID, string(wake), true)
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
			if _, parksProgram := lease.Program(); parksProgram {
				input := pending.actionableInput(sessionID)
				if phaseAdvancedWake(input) {
					if reason, err := l.Nudges.Policy.hostWakeSkipReason(ctx, input); reason != "" {
						if reason == api.WakeReasonLookupFailed {
							l.Nudges.holdUnread(ctx, sessionID, pending, l.Nudges.actionabilityUnread(ctx, sessionID, err))
						} else {
							pending.recordPolicySkip(reason)
						}
						return true, true
					}
				}
				switch l.interruptParkedProgram(ctx, sessionID, true) {
				case parkEnded:
					// The wake proceeds; its turn receives the interrupted program's result.
					return false, false
				case parkDeferred:
					// The program's result exists once its job has started or failed to.
					l.Nudges.hold(sessionID, &pending, true)
					return true, true
				case parkIgnored:
				}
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
			lease: lease, status: "resolved", winner: condition, guard: generationGuard(sessionID, in, condition),
			settled: func(ctx context.Context, answer waitAnswer) {
				if !answer.won {
					l.raiseAgain(ctx, sessionID, pending, answer)
					return
				}
				l.settleRefreshLease(lease)
				activity := l.Waits.beginWaitDelivery(ctx, sessionID, lease.ToolCallID)
				winner := l.Deliveries.rememberWaitDelivery(ctx, sessionID, lease.ProjectID, lease.ID, condition, activity, pending)
				pending.ticket.Routed(lease.ID, &winner.handoff)
				l.Waits.BreakSleep(ctx, sessionID, string(wake), false)
				l.Deliveries.runWaitResumeAsync(ctx, sessionID)
			},
		})
		switch {
		case held:
			pending.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", "")
		case answer.stale:
			if attempt+1 == maxGenerationCommitAttempts {
				l.Nudges.holdUnread(ctx, sessionID, pending, awaitstore.ErrGenerationMismatch)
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
func generationGuard(sessionID string, in waitMatchInput, winner awaitstore.Condition) *awaitstore.ParentGenerationGuard {
	if !in.hasGeneration || !conditionDependsOnWorkerGeneration(winner) {
		return nil
	}
	return &awaitstore.ParentGenerationGuard{ParentSessionID: sessionID, Expected: in.WholeSet.Generation}
}

// resolveSubscribedWorkerWait ends the wait that a delivered worker outcome
// answers. The outcome's own wake may be spent by then, and a canceled worker
// raises none, so what cannot be read here is retried here.
func (l *WaitSubscriptions) resolveSubscribedWorkerWait(ctx context.Context, sessionID string, delivered pendingLoopWake) {
	store, jobID := l.durableWaitStore(), delivered.completingJobID
	if store == nil || strings.TrimSpace(jobID) == "" {
		return
	}
	owed, err := l.completionOwed(ctx, sessionID, jobID)
	if err != nil {
		l.Nudges.holdUnread(ctx, sessionID, delivered, err)
		return
	}
	for range maxGenerationCommitAttempts {
		lease, active, err := store.ForSession(ctx, sessionID)
		if err != nil {
			l.Nudges.holdUnread(ctx, sessionID, delivered, err)
			return
		}
		if !active || lease.WorkerJobID != "" {
			return
		}
		triggers, _ := triggersFromConditions(lease.Conditions)
		in := l.matchInput(ctx, sessionID, delivered)
		in.Conditions = lease.Conditions
		in.WorkerHandles = workerHandlesFromConditions(lease.Conditions)
		winner, matched := waitConditionForWake(triggers, in)
		if in.undecided(triggers, matched) {
			l.Nudges.holdUnread(ctx, sessionID, delivered, in.unread)
			return
		}
		// The coordinator can see a result before its delivery is acknowledged.
		// That result wakes nothing, but a wait whose whole set has finished ends.
		if !owed && !in.CycleIdle {
			return
		}
		if !matched {
			return
		}
		if winner.Outcome == "" {
			winner.Outcome = awaitstore.OutcomeSatisfied
		}
		answer, _ := l.end(ctx, &waitEnding{
			lease: lease, status: "resolved", winner: winner, guard: generationGuard(sessionID, in, winner),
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
	l.Nudges.holdUnread(ctx, sessionID, delivered, awaitstore.ErrGenerationMismatch)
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

// matchInput reads what a wake says of the session's workers, once for each
// wait it is judged against.
func (l *WaitSubscriptions) matchInput(ctx context.Context, sessionID string, pending pendingLoopWake) waitMatchInput {
	in := waitMatchInput{
		Wake: pending.wake, CompletingJobID: pending.completingJobID, Subject: pending.legID,
		NeedsDecision: pending.env.HasWorkerDecision(),
	}
	if pending.wake == anchor.WorkerRoundNotice || pending.wake == anchor.WorkerMessageReceived || pending.wake == anchor.WorkerPrerequisiteBlocked {
		if strings.TrimSpace(pending.legID) != "" {
			worker, nameErr := l.workerName(ctx, pending.legID)
			in.Worker = worker
			in.unread = errors.Join(in.unread, nameErr)
		}
		return in
	}
	if !isOwedParentWorkerWake(pending.wake, pending.completingJobID) {
		return in
	}
	worker, nameErr := l.workerName(ctx, pending.completingJobID)
	whole, hasGeneration, wholeErr := l.Cycles.WholeSetWait(ctx, sessionID, pending.completingJobID)
	overlayDue, overlayErr := l.OverlayPromoteDue(ctx, sessionID)
	in.Worker, in.WholeSet, in.hasGeneration, in.OverlayPromoteDue = worker, whole, hasGeneration, overlayDue
	in.CycleIdle = whole.Known && whole.Satisfied
	in.unread = errors.Join(nameErr, wholeErr, overlayErr)
	return in
}

// activeMatchInput is matchInput for the wait that holds the session now.
func (l *WaitSubscriptions) activeMatchInput(ctx context.Context, sessionID string, pending pendingLoopWake) waitMatchInput {
	in := l.matchInput(ctx, sessionID, pending)
	in.Conditions = l.Waits.sleep.activeConditions(sessionID)
	in.ProcessHandles, in.WorkerHandles = l.Waits.ActiveProcessHandles(sessionID), l.Waits.activeWorkerHandles(sessionID)
	in.RefusalHandles = l.Waits.activeRefusalHandles(sessionID)
	owed, err := l.checkWorkerCompletion(ctx, sessionID, pending.wake, pending.completingJobID)
	in.CompletionNotOwed = !owed
	in.unread = errors.Join(in.unread, err)
	return in
}

// workerName names the worker a wake's job belongs to.
func (l *WaitSubscriptions) workerName(ctx context.Context, jobID string) (string, error) {
	deps := l.loopDeps()
	if deps.WorkerName == nil || strings.TrimSpace(jobID) == "" {
		return "", nil
	}
	return deps.WorkerName(ctx, strings.TrimSpace(jobID))
}

// OverlayPromoteDue reports whether a worker's changes wait to be integrated.
func (l *WaitSubscriptions) OverlayPromoteDue(ctx context.Context, sessionID string) (bool, error) {
	deps := l.loopDeps()
	if deps.HostWakeOverlayPromoteDue == nil {
		return false, nil
	}
	return deps.HostWakeOverlayPromoteDue(ctx, sessionID)
}

// overlayMayBeDue also holds while that cannot be read. A wait that subscribes
// to it reads it again when a wake comes.
func (l *WaitSubscriptions) overlayMayBeDue(ctx context.Context, sessionID string) bool {
	due, err := l.OverlayPromoteDue(ctx, sessionID)
	return due || err != nil
}

// waitWakeAccepted reports whether the active wait lets a wake through, and
// whether that cannot be said until in.unread is read.
func (l *WaitSubscriptions) waitWakeAccepted(ctx context.Context, sessionID string, pending pendingLoopWake) (in waitMatchInput, accepted, undecided bool) {
	if isAlwaysWakeInform(pending.inform) || isAlwaysWakeNudge(pending.wake) || !l.Waits.IsSleeping(sessionID) {
		return waitMatchInput{}, true, false
	}
	in = l.activeMatchInput(ctx, sessionID, pending)
	triggers := l.Waits.Triggers(sessionID)
	accepted = waitEventMatches(triggers, in)
	return in, accepted, in.undecided(triggers, accepted)
}

// matchesActiveWait also holds for a wake the wait cannot be asked about yet.
func (l *WaitSubscriptions) matchesActiveWait(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	if !l.Waits.IsSleeping(sessionID) {
		return false
	}
	in := l.activeMatchInput(ctx, sessionID, pending)
	triggers := l.Waits.Triggers(sessionID)
	_, matched := waitConditionForWake(triggers, in)
	return matched || in.undecided(triggers, matched)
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
	wake, completingJobID := pending.wake, pending.completingJobID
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
			l.Nudges.holdUnread(ctx, sessionID, pending, err)
			return true
		}
		if stale {
			owed, err := l.checkWorkerCompletion(ctx, sessionID, wake, completingJobID)
			if err != nil {
				l.Nudges.holdUnread(ctx, sessionID, pending, err)
				return true
			}
			if owed {
				l.Waits.BreakSleep(ctx, sessionID, "stale_idle_yield:"+string(wake), false)
				return false
			}
		}
	}
	in, accepted, undecided := l.waitWakeAccepted(ctx, sessionID, pending)
	if undecided {
		l.Nudges.holdUnread(ctx, sessionID, pending, in.unread)
		return true
	}
	if !accepted {
		if shouldDeferForAllWorkersIdle(l.Waits.Triggers(sessionID), wake, completingJobID) && !in.WholeSet.Satisfied {
			l.Nudges.deferNudge(ctx, sessionID, pending)
			return true
		}
		holdKind, err := l.Waits.activeGenuineHoldKind(ctx, sessionID)
		if err != nil {
			l.Nudges.holdUnread(ctx, sessionID, pending, err)
			return true
		}
		if holdKind != SleepHoldNone && isOwedParentWorkerWake(wake, completingJobID) {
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
			l.Waits.BreakSleep(ctx, sessionID, string(wake), true)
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
	l.Waits.BreakSleep(ctx, sessionID, string(pending.wake), false)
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
