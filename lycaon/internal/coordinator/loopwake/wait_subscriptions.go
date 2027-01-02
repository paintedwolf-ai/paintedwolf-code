package loopwake

import (
	"context"
	"encoding/json"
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
	ProcessRunning            func(sessionID string, handles []string) bool
	ProcessState              func(sessionID, handle string) (known, running bool)
	ProcessSubject            func(sessionID, handle string) string
	ProcessEndedSince         func(ctx context.Context, sessionID string, since time.Time) (handle, report string, ended bool, err error)
	ScanCycleOpen             func(ctx context.Context, sessionID string) bool
	WorkerName                func(ctx context.Context, jobID string) (string, error)
	HasMessage                func(ctx context.Context, sessionID, messageID string) (bool, error)
}
type WaitSubscriptions struct {
	waitReports workeroutcomes.WaitReports
	Policy      *HostWakePolicy

	depsMu       sync.RWMutex
	deps         WaitSubscriptionsDeps
	waitStore    *awaitstore.Store
	watchStore   *watch.Store
	clockVal     commandprogram.Clock
	cacheRefresh *cacherefresh.Manager
	// parkedPrograms holds each session's parked command call.
	parkedPrograms    sync.Map
	endings           waitEndings
	lostProgramResult func(ctx context.Context, sessionID, programID string, resume json.RawMessage) (tools.ProgramReceipt, error)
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
		in.ProcessHandles, in.WorkerHandles = processHandles, conditionTargets(lease.Conditions, WaitTriggerNextWorkerDone).filter()
		in.RefusalHandles = l.Waits.activeRefusalHandles(sessionID)
		condition, matched := waitConditionForWake(triggers, in)
		if in.undecided(triggers, matched) {
			l.Nudges.holdUnread(ctx, sessionID, pending, in.unread)
			return true, true
		}
		if matched {
			report := processWakeReport(ctx, wake, env)
			if report == "" && pending.dropTold() {
				return true, true
			}
			if report != "" {
				condition.Report = report
			}
		}
		if condition.Outcome == "" {
			condition.Outcome = awaitstore.OutcomeSatisfied
		}
		workerOwned := strings.TrimSpace(lease.WorkerJobID) != ""
		if !matched {
			if workerOwned {
				pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", lease.ID)
				return true, false
			}
			if _, parksProgram := lease.Program(); parksProgram {
				if isOwedParentWorkerWake(wake, completingJobID) && parkedOwnProgram(l, sessionID) {
					if in.unread != nil || !in.WholeSet.Known {
						l.Nudges.holdUnread(ctx, sessionID, pending, unknownReadError(in.unread, in.WholeSet.Unknown, sessionID, "worker state unknown for parked program wake"))
						return true, true
					}
					proj := parkedWorkerProjection(in)
					if !workerWakeProjectionAdmissible(proj) {
						pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", lease.ID)
						return true, true
					}
					holdKind, err := l.Waits.activeGenuineHoldKind(ctx, sessionID)
					if err != nil {
						l.Nudges.holdUnread(ctx, sessionID, pending, err)
						return true, true
					}
					if holdKind != SleepHoldNone {
						l.Nudges.holdWakeUntilRelease(ctx, sessionID, pending, holdReasonForKind(holdKind))
						return true, true
					}
					switch detachParkedProgramForWorkers(l, ctx, sessionID, proj, pending.ticket) {
					case parkEnded, parkDeferred:
						return true, false
					case parkIgnored:
					}
				}
				if anchor.AboutRunningWorker(wake) || in.NeedsDecision {
					if parkedAtHostWait(l, sessionID) && !l.parkedOnWorkers(sessionID) {
						pending.ticket.Record(api.WakeStateHeld, api.WakeReasonActiveHold, "", lease.ID)
						return true, true
					}
					pending.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", lease.ID)
					if l.resumeParkedProgram(ctx, sessionID, pending.ticket) != parkIgnored {
						return true, false
					}
				}
				input := pending.actionableInput(sessionID)
				isAdvance := phaseAdvancedWake(input)
				if isAdvance {
					if reason, err := l.Nudges.Policy.hostWakeSkipReason(ctx, input); reason != "" {
						if reason == api.WakeReasonLookupFailed {
							l.Nudges.holdUnread(ctx, sessionID, pending, l.Nudges.actionabilityUnread(ctx, sessionID, err))
						} else {
							pending.recordPolicySkip(reason)
						}
						return true, true
					}
				}
				var answer parkAnswer
				if isAdvance {
					answer = l.endParkedProgramForAdvance(ctx, sessionID)
				} else {
					answer = l.interruptParkedProgram(ctx, sessionID, true)
				}
				switch answer {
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
					if !workerOwned || answer.stale {
						l.raiseAgain(ctx, sessionID, pending, answer)
					}
					return
				}
				observeRefusal(wake, env)
				l.settleRefreshLease(lease)
				if workerOwned {
					// The queue delivers the result when the worker resumes.
					l.Waits.BreakSleep(ctx, sessionID, string(wake), true)
					return
				}
				activity := l.Waits.beginWaitDelivery(ctx, sessionID, lease.ToolCallID)
				winner := l.Deliveries.rememberWaitDelivery(ctx, sessionID, lease.ProjectID, lease.ID, condition, activity)
				pending.ticket.Routed(lease.ID, &winner.handoff)
				l.Waits.BreakSleep(ctx, sessionID, string(wake), false)
				l.Deliveries.runWaitResumeAsync(ctx, sessionID)
			},
		})
		switch {
		case workerOwned && (held || answer.won):
			pending.ticket.Record(api.WakeStateRoutedToWait, "", "", lease.ID)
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

// dropTold ends a wake for a refused program's failure that the agent has been
// told of since, by the job's end or a look at it.
func (p pendingLoopWake) dropTold() bool {
	if p.wake != anchor.ProcessRefused || p.env.Observation == nil || !p.env.Observation.Observed() {
		return false
	}
	p.ticket.Record(api.WakeStateSkipped, api.WakeReasonNonActionable, "", "")
	return true
}

// observeRefusal records that a wait delivered a command's refusals, so its next
// notice starts after them.
func observeRefusal(wake anchor.ID, env anchor.Envelope) {
	if wake == anchor.ProcessRefused && env.Observation != nil {
		env.Observation.Observe()
	}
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

// resolveOwedWait ends the session's wait when the finished result satisfies
// it. What cannot be read is asked for again with the open rows.
func (l *WaitSubscriptions) resolveOwedWait(ctx context.Context, sessionID string, result OwedResult) {
	pending := pendingLoopWake{asksOwed: true, dedupKey: wakeDedupKey{owner: sessionID, owed: true}}
	l.resolveSubscribedWait(ctx, sessionID, pending.aimedAt(result), false)
}

// resolveSubscribedWait ends the wait that a finished result answers. A
// canceled worker raises no wake of its own, so what cannot be read here is
// retried here. With wholeSetOnly, one finished worker is no answer while
// others still work.
func (l *WaitSubscriptions) resolveSubscribedWait(ctx context.Context, sessionID string, delivered pendingLoopWake, wholeSetOnly bool) {
	if l.durableWaitStore() == nil {
		return
	}
	for range maxGenerationCommitAttempts {
		lease, active, err := l.sessionWait(ctx, sessionID)
		if err != nil {
			l.Nudges.holdUnread(ctx, sessionID, delivered, err)
			return
		}
		if !active || lease.WorkerJobID != "" {
			return
		}
		if _, parksProgram := lease.Program(); parksProgram {
			maybeDetachParkedProgramForWorkers(l, ctx, sessionID, delivered)
			return
		}
		triggers, _ := triggersFromConditions(lease.Conditions)
		in := l.matchInput(ctx, sessionID, delivered)
		in.Conditions = lease.Conditions
		in.WorkerHandles = conditionTargets(lease.Conditions, WaitTriggerNextWorkerDone).filter()
		winner, matched := waitConditionForWake(triggers, in)
		if in.undecided(triggers, matched) {
			l.Nudges.holdUnread(ctx, sessionID, delivered, in.unread)
			return
		}
		if !matched || wholeSetOnly && !in.CycleIdle {
			return
		}
		if winner.Outcome == "" {
			winner.Outcome = awaitstore.OutcomeSatisfied
		}
		answer, _ := l.end(ctx, &waitEnding{
			lease: lease, status: "resolved", winner: winner, guard: generationGuard(sessionID, in, winner),
			settled: func(ctx context.Context, answer waitAnswer) {
				if answer.won {
					l.resumeResolvedLease(ctx, lease, winner, nil)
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
		waitReports: l.waitReports,
		Wake:        pending.wake, CompletingJobID: pending.completingJobID, Subject: pending.legID,
		NeedsDecision: pending.env.HasWorkerDecision(),
	}
	if !isOwedParentWorkerWake(pending.wake, pending.completingJobID) {
		return in
	}
	worker, nameErr := l.workerName(ctx, wakeWorkerJob(in.Wake, in.Subject, in.CompletingJobID))
	in.nameUnread = nameErr != nil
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
	return l.concernsActiveWait(ctx, sessionID, pending)
}

// matchesActiveWait also holds for a wake the wait cannot be asked about yet.
func (l *WaitSubscriptions) matchesActiveWait(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	if !l.Waits.IsSleeping(sessionID) {
		return false
	}
	_, concerns, undecided := l.concernsActiveWait(ctx, sessionID, pending)
	return concerns || undecided
}

// concernsActiveWait reports whether a wake ends the wait that holds the
// session, and whether that cannot be said until in.unread is read.
func (l *WaitSubscriptions) concernsActiveWait(ctx context.Context, sessionID string, pending pendingLoopWake) (in waitMatchInput, concerns, undecided bool) {
	in = l.activeMatchInput(ctx, sessionID, pending)
	triggers := l.Waits.Triggers(sessionID)
	concerns = waitEventMatches(triggers, in)
	// A query cannot see what a running worker asks, so a parked program that
	// waits for workers ends for it, as a wait on those workers does.
	if !concerns && anchor.AboutRunningWorker(pending.wake) && l.parkedOnWorkers(sessionID) {
		concerns = in.aboutRunningRound()
		return in, concerns, !concerns && in.unread != nil && (in.nameUnread || !NeedsRepair(in.unread))
	}
	if isOwedParentWorkerWake(pending.wake, pending.completingJobID) && parkedOwnProgram(l, sessionID) {
		if in.unread != nil || !in.WholeSet.Known {
			in.unread = unknownReadError(in.unread, in.WholeSet.Unknown, sessionID, "worker state unknown for parked program wake")
			return in, false, true
		}
		if !workerWakeProjectionAdmissible(parkedWorkerProjection(in)) {
			return in, false, false
		}
		holdKind, err := l.Waits.activeGenuineHoldKind(ctx, sessionID)
		if err != nil {
			in.unread = err
			return in, false, true
		}
		if holdKind != SleepHoldNone {
			return in, false, false
		}
		return in, true, false
	}
	if concerns && isOwedParentWorkerWake(pending.wake, pending.completingJobID) && parkedAtHostWait(l, sessionID) && !l.parkedOnWorkers(sessionID) {
		return in, false, false
	}
	return in, concerns, in.undecided(triggers, concerns)
}

func parkedWorkerProjection(in waitMatchInput) workeroutcomes.WholeSetProjection {
	proj := in.WholeSet
	if in.NeedsDecision && proj.InterruptReason != workeroutcomes.WaitInterruptDecision {
		proj.InterruptReason = workeroutcomes.WaitInterruptDecision
		if len(proj.AskingWorkers) == 0 {
			proj.AskingWorkers = []workeroutcomes.WorkerRoundKey{{WorkerName: in.workerHandle(in.CompletingJobID)}}
		}
	}
	return proj
}

func maybeDetachParkedProgramForWorkers(l *WaitSubscriptions, ctx context.Context, sessionID string, delivered pendingLoopWake) {
	if !parkedOwnProgram(l, sessionID) || !isOwedParentWorkerWake(delivered.wake, delivered.completingJobID) {
		return
	}
	in := l.matchInput(ctx, sessionID, delivered)
	if in.unread != nil || !in.WholeSet.Known {
		l.Nudges.holdUnread(ctx, sessionID, delivered, unknownReadError(in.unread, in.WholeSet.Unknown, sessionID, "worker state unknown for parked program wake"))
		return
	}
	proj := parkedWorkerProjection(in)
	if !workerWakeProjectionAdmissible(proj) {
		return
	}
	holdKind, err := l.Waits.activeGenuineHoldKind(ctx, sessionID)
	if err != nil {
		l.Nudges.holdUnread(ctx, sessionID, delivered, err)
		return
	}
	if holdKind != SleepHoldNone {
		return
	}
	detachParkedProgramForWorkers(l, ctx, sessionID, proj, nil)
}

func isOwedParentWorkerWake(wake anchor.ID, completingJobID string) bool {
	return strings.TrimSpace(completingJobID) != "" || anchor.AboutRunningWorker(wake) ||
		wake == anchor.WorkerTaskFinished || wake == anchor.LegFinished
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
			l.Waits.BreakSleep(ctx, sessionID, "stale_idle_yield:"+string(wake), false)
			return false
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
	winner, ready := l.Deliveries.waitWinner(sessionID)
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
