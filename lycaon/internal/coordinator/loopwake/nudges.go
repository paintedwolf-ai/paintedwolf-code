package loopwake

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type NudgesDeps struct {
	BoardWillForceInject    func(ctx context.Context, sess *api.Session, run api.CoordinatorRunContext) bool
	CoordinatorFrame        inject.CoordinatorTurnFrameSource
	GetSession              func(ctx context.Context, sessionID string) (*api.Session, error)
	HasQueuedKick           func(sessionID, kickID string) bool
	OnLoopQuiescent         func(ctx context.Context, sessionID string)
	OnReadRecoveryExhausted func(ctx context.Context, sessionID string, err error)
	QueueInform             func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope)
}
type Nudges struct {
	lifetimes     wakeLifetimes
	outcomes      *actionoutcome.Sessions
	depsMu        sync.RWMutex
	deps          NudgesDeps
	pendingDrain  sync.Map
	pendingQueues sync.Map

	retryBaseDelay       time.Duration
	maxReadRetryAttempts int
	retriesStopped       atomic.Bool
	nudgeSeq             atomic.Uint64
	Admission            *Admission
	Turns                *HostTurns
	Policy               *HostWakePolicy
	Observations         *PromptObservations
	Facts                *SessionFacts
	Deliveries           *WaitDeliveries
	Subscriptions        *WaitSubscriptions
	Waits                *Waits
	Cycles               *WorkerCycles
}

func (l *Nudges) setDeps(deps NudgesDeps) { l.depsMu.Lock(); l.deps = deps; l.depsMu.Unlock() }
func (l *Nudges) loopDeps() NudgesDeps {
	if l == nil {
		return NudgesDeps{}
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.deps
}
func (l *Nudges) Nudge(ctx context.Context, sessionID string, wake, inform anchor.ID, legID string, env anchor.Envelope) *actionoutcome.Ticket {
	return l.nudgeNow(ctx, sessionID, pendingLoopWake{wake: wake, inform: inform, legID: legID, env: env}, false)
}
func (l *Nudges) NudgeAfterWorkerJobTerminal(
	ctx context.Context,
	sessionID, completingJobID string,
	wake, inform anchor.ID,
	legID string,
	env anchor.Envelope,
) *actionoutcome.Ticket {
	return l.nudgeNow(ctx, sessionID, pendingLoopWake{wake: wake, inform: inform, legID: legID, completingJobID: completingJobID, env: env}, false)
}

// The workflow caller registers the action. Only an async owner may run the prompt.
func (l *Nudges) ResumeWorkflow(ctx context.Context, sessionID string, inform anchor.ID) {
	_ = l.nudgeNow(context.WithoutCancel(ctx), sessionID, pendingLoopWake{wake: anchor.PhaseAdvanced, inform: inform}, true)
}

// WakeWorkflowPhase wakes the coordinator for a workflow phase at the claimed
// committed phase entry with its typed envelope and workflow-release semantics.
func (l *Nudges) WakeWorkflowPhase(ctx context.Context, sessionID, runID string, entryID int64, env anchor.Envelope) {
	_ = l.nudgeNow(context.WithoutCancel(ctx), sessionID, pendingLoopWake{
		wake:    anchor.PhaseAdvanced,
		runID:   strings.TrimSpace(runID),
		entryID: entryID,
		env:     env,
	}, true)
}

// RunWatchWake records a watch's existing admission path without queuing a second turn.
func (l *Nudges) RunWatchWake(ctx context.Context, sessionID, source string, dispatch func(context.Context) error) error {
	if l == nil {
		return dispatch(ctx)
	}
	finish, open := l.lifetimes.enter(sessionID)
	seq := l.nextSequence()
	if !open {
		actionoutcome.ClosedTicket(ctx, sessionID, seq, source)
		return lifecycle.ErrStopping
	}
	defer finish()
	ticket := l.outcomes.For(sessionID).Receive(ctx, sessionID, seq, source)
	err := dispatch(actionoutcome.WithSuppliedRequest(ctx, ticket))
	ticket.RefuseBeforeAdmission(preAdmissionReason(err))
	return err
}

func (l *Nudges) routeProgramRefusal(ctx context.Context, sessionID, leaseID string, handoff *actionoutcome.Handoff) {
	if l == nil {
		return
	}
	finish, open := l.lifetimes.enter(sessionID)
	seq := l.nextSequence()
	if !open {
		actionoutcome.ClosedTicket(ctx, sessionID, seq, "program_refused")
		return
	}
	defer finish()
	ticket := l.outcomes.For(sessionID).Receive(ctx, sessionID, seq, "program_refused")
	ticket.Routed(leaseID, handoff)
}

func (l *Nudges) nudgeNow(ctx context.Context, sessionID string, pending pendingLoopWake, workflowRelease bool) *actionoutcome.Ticket {
	wake := pending.wake
	if l == nil || strings.TrimSpace(sessionID) == "" || wake == "" {
		return nil
	}
	finish, open := l.lifetimes.enter(sessionID)
	seq := l.nextSequence()
	if !open {
		return actionoutcome.ClosedTicket(ctx, sessionID, seq, string(wake))
	}
	defer finish()
	q := l.sessionPendingQueue(sessionID)
	ticket := l.outcomes.For(sessionID).Receive(ctx, sessionID, seq, string(wake))
	if p := pending.env.PhaseEntryPrompt; p != nil {
		ticket.SetPhaseEntryPrompt(p.RunID, p.PhaseID, p.EntryID)
	}
	pending.queue, pending.ticket = q, ticket
	pending.workflowRelease = workflowRelease
	pending.seq, pending.raisedAt = seq, l.Waits.nowUTC()
	if wake == anchor.PhaseAdvanced {
		if pending.runID == "" || pending.entryID <= 0 {
			if run, vars, ok := l.Facts.activeRunAndVars(ctx, sessionID); ok && run != nil {
				pending.runID, pending.entryID = run.ID, runstate.PhaseWakeFromVars(vars, run).EntryID
			}
		}
	} else if pending.runID == "" {
		pending.runID = l.Facts.activeRunID(ctx, sessionID)
	}
	pending.dedupKey = buildWakeDedupKey(sessionID, pending.runID, wake, pending.legID, pending.completingJobID, pending.leaseID, pending.env)
	l.deliverNudge(ctx, sessionID, pending)
	if workflowRelease && !l.Waits.isExplicitlyStopped(sessionID) {
		l.Waits.clearStaleGenuineHoldSleep(ctx, sessionID)
		if _, ready := q.peek(); !ready && (q.hasHeld() || q.hasDeferred()) {
			l.schedulePendingDrain(actionoutcome.IndependentWork(ctx), sessionID, false)
		}
	}
	return ticket
}

func buildWakeDedupKey(sessionID, runID string, wake anchor.ID, legID, completingJobID, leaseID string, env anchor.Envelope) wakeDedupKey {
	jobID := strings.TrimSpace(completingJobID)
	if jobID == "" && anchor.AboutRunningWorker(wake) {
		jobID = strings.TrimSpace(legID)
	}
	outcome := string(wake)
	if env.HasWorkerDecision() {
		outcome += ":decision"
	}
	return wakeDedupKey{
		owner:   strings.TrimSpace(sessionID),
		runID:   strings.TrimSpace(runID),
		jobID:   jobID,
		attempt: env.WorkerAttempt,
		outcome: outcome,
		leaseID: strings.TrimSpace(leaseID),
	}
}

// settledWithoutDelivery ends a wake that carries no turn of its own: a retried
// settlement or recovery, or any wake of a session its user stopped.
func (l *Nudges) settledWithoutDelivery(ctx context.Context, sessionID string, pending pendingLoopWake) bool {
	if pending.retryParkedSettle {
		if err := l.Subscriptions.retryParkedProgramSettle(ctx, sessionID, pending.leaseID); err != nil {
			l.deferForReadRetry(ctx, sessionID, pending, err)
			return true
		}
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", pending.leaseID)
		return true
	}
	if l.Waits.isExplicitlyStopped(sessionID) {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonUserStopped, "", "")
		return true
	}
	if pending.recoverOwedOnRetry {
		if err := recoverOwedWorkerWakesForSession(ctx, l.Subscriptions, l.Subscriptions.durableWaitStore(), sessionID); err != nil {
			l.deferForReadRetry(ctx, sessionID, pending, err)
			return true
		}
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", "")
		return true
	}
	if pending.retryTimerSettle {
		shouldWake, err := l.Waits.settleExpiredTimer(ctx, sessionID, pending.leaseID, pending.leaseLookupFailed, pending.timerUntil)
		if err != nil {
			l.deferForReadRetry(ctx, sessionID, pending, err)
			return true
		}
		if !shouldWake {
			pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", pending.leaseID)
			return true
		}
		loopLogSleep(sessionID, "timer_fire", pending.timerReason, pending.timerUntil)
		_ = l.Nudge(ctx, sessionID, anchor.WaitTimerFired, anchor.WaitTimerFired, "", anchor.Envelope{})
		return true
	}
	return false
}

func (l *Nudges) deliverNudge(ctx context.Context, sessionID string, pending pendingLoopWake) {
	// Retried and released continuations follow the same dispatch path as their first attempt.
	if pending.settlementContinuation {
		l.enqueuePending(sessionID, pending)
		l.schedulePendingDrain(ctx, sessionID, true)
		return
	}
	ticket, finishClaim := pending.ticket.Attempt()
	pending.ticket = ticket
	defer finishClaim()
	wake, inform, legID, completingJobID, env := pending.wake, pending.inform, pending.legID, pending.completingJobID, pending.env
	if l.settledWithoutDelivery(ctx, sessionID, pending) {
		return
	}
	if owed, err := l.Subscriptions.checkWorkerCompletion(ctx, sessionID, wake, completingJobID); err != nil {
		l.deferForReadRetry(ctx, sessionID, pending, err)
		return
	} else if !owed {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", "")
		return
	}
	deps := l.loopDeps()
	// A wait that a worker notice resumes reports only that it ended, so the
	// notice itself is queued before any route can consume the wake.
	if (wake == anchor.WorkerRoundNotice || wake == anchor.WorkerPrerequisiteBlocked) && !pending.informHandled && deps.QueueInform != nil {
		noticeEnv := env
		noticeEnv.Subject = legID
		deps.QueueInform(ctx, sessionID, inform, noticeEnv)
		pending.informHandled = true
	}
	if l.Subscriptions.resumePendingWait(ctx, sessionID, pending) {
		return
	}
	// A subscribed result belongs to its lease, even after its originating batch closes.
	if l.Subscriptions.matchesActiveWait(ctx, sessionID, pending) && l.Subscriptions.routeWaitWake(ctx, sessionID, pending) {
		return
	}
	liveBatch := l.Policy.coordinatorBatchState(ctx, sessionID)
	if isStaleBatchSeq(liveBatch, env) {
		l.Policy.dropStaleBatchWake(ctx, sessionID, liveBatch)
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonStaleBatch, "", "")
		return
	}
	if l.Observations.wakeConsumed(ctx, sessionID, pending) || l.Subscriptions.routeWaitWake(ctx, sessionID, pending) {
		return
	}
	if wake == anchor.WorkerTaskFinished && l.Deliveries.retainBatchCompletion(sessionID, pending) {
		return
	}
	blocked := l.Turns.hostTurnBlocked(ctx, sessionID)
	// A wake about a running worker is actionable while its job runs.
	perJobWake := strings.TrimSpace(completingJobID) != "" || anchor.AboutRunningWorker(wake)
	if !perJobWake {
		if admissible, readErr := l.Cycles.wakeAdmissionState(ctx, sessionID, completingJobID); readErr != nil {
			l.deferForReadRetry(ctx, sessionID, pending, readErr)
			return
		} else if !admissible {
			l.deferNudge(ctx, sessionID, pending)
			return
		}
	}
	purpose := dispatchWake
	if pending.workflowRelease {
		purpose = dispatchWorkflowRelease
	}
	state, reason, admErr := l.Admission.decision(ctx, sessionID, purpose)
	if admErr != nil {
		l.deferForReadRetry(ctx, sessionID, pending, admErr)
		return
	}
	busy := state == api.WakeStateDeferred
	if !perJobWake {
		if admissible, readErr := l.Cycles.wakeAdmissionState(ctx, sessionID, ""); readErr != nil {
			l.deferForReadRetry(ctx, sessionID, pending, readErr)
			return
		} else if !admissible {
			l.deferNudge(ctx, sessionID, pending)
			return
		}
	}
	skipIn := HostWakeActionableInput{
		SessionID:       sessionID,
		Wake:            wake,
		Inform:          inform,
		CompletingJobID: completingJobID,
		Env:             env,
	}
	// Prompt execution defers actionability until the wake drains.
	if !busy && !blocked {
		if reason, skip := l.Policy.hostWakeSkipReason(ctx, skipIn); skip {
			if reason == api.WakeReasonLookupFailed {
				l.deferForReadRetry(ctx, sessionID, pending, fmt.Errorf("host wake actionability lookup failed"))
				return
			}
			pending.recordPolicySkip(reason)
			if reason == api.WakeReasonTurnRearm {
				l.Waits.rearmSleepAfterSkip(ctx, sessionID)
			} else {
				// Rejected wakes preserve the active hold.
				l.Waits.parkForActiveHold(ctx, sessionID)
			}
			return
		}
	}
	shouldKick := !pending.informHandled && inform != ""
	if shouldKick && inform == anchor.LegFinished && anchor.OmitInformWhenBoardReinjected(inform) &&
		deps.BoardWillForceInject != nil && deps.CoordinatorFrame != nil {
		if sess, err := deps.GetSession(ctx, sessionID); err == nil && sess != nil {
			frame, err := deps.CoordinatorFrame.BuildCoordinatorTurnFrame(ctx, sessionID, sess)
			if err == nil && deps.BoardWillForceInject(ctx, sess, frame.RunContext) {
				shouldKick = false
			}
		}
	}
	if shouldKick && deps.QueueInform != nil {
		emitEnv := env
		// A per-subject fact queues beside the same kick for other subjects.
		emitEnv.Subject = kickSubject(inform, legID, completingJobID)
		if liveBatch.Seq > 0 {
			emitEnv.BatchSeq = liveBatch.Seq
			emitEnv.BatchSeqSet = true
		}
		deps.QueueInform(ctx, sessionID, inform, emitEnv)
	}
	pending.informHandled = true
	if blocked {
		l.deferPromptWake(ctx, sessionID, pending)
		return
	}
	if state != "" && !busy {
		if state == api.WakeStateHeld && isOwedParentWorkerWake(wake, completingJobID) {
			l.holdWakeUntilRelease(ctx, sessionID, pending, reason)
			l.Waits.parkForActiveHold(ctx, sessionID)
			return
		}
		pending.ticket.Record(state, reason, "", "")
		// A denied wake leaves the active hold in place.
		l.Waits.parkForActiveHold(ctx, sessionID)
		return
	}
	if busy {
		if wake == anchor.WaitTimerFired {
			pending.ticket.Record(api.WakeStateDropped, api.WakeReasonPrecedenceBusy, "", "")
			return
		}
		l.deferPromptWake(ctx, sessionID, pending)
		return
	}
	if (wake == anchor.WorkerTaskFinished || wake == anchor.LegFinished) &&
		l.Cycles.workerCycleIdle(ctx, sessionID, completingJobID) {
		l.Waits.DisarmTimerBackstop(ctx, sessionID)
	}
	l.enqueuePending(sessionID, pending)
	l.schedulePendingDrain(ctx, sessionID, false)
}
func (l *Nudges) NudgeScanFinished(ctx context.Context, sessionID, scanID string, env anchor.Envelope) {
	_ = l.Nudge(ctx, sessionID, anchor.ScanFinished, anchor.ScanFinished, scanID, env)
}
func (l *Nudges) NudgeProcessFinished(ctx context.Context, sessionID, handle string, env anchor.Envelope) {
	_ = l.Nudge(ctx, sessionID, anchor.ProcessFinished, anchor.ProcessFinished, handle, env)
}
func (l *Nudges) NudgeProcessRefused(ctx context.Context, sessionID, handle string, env anchor.Envelope) {
	_ = l.Nudge(ctx, sessionID, anchor.ProcessRefused, anchor.ProcessRefused, handle, env)
}
func (l *Nudges) NudgeWorkerRoundNotice(ctx context.Context, sessionID, jobID string, env anchor.Envelope) {
	_ = l.Nudge(ctx, sessionID, anchor.WorkerRoundNotice, anchor.WorkerRoundNotice, jobID, env)
}
func (l *Nudges) NudgeWorkerPrerequisiteBlocked(ctx context.Context, sessionID, jobID string, env anchor.Envelope) {
	_ = l.Nudge(ctx, sessionID, anchor.WorkerPrerequisiteBlocked, anchor.WorkerPrerequisiteBlocked, jobID, env)
}

// NudgeWorkerMessage wakes a coordinator for a message from running job
// jobID that needs a reply. It has no inform: the message itself reaches the
// coordinator on its next request's message page.
func (l *Nudges) NudgeWorkerMessage(ctx context.Context, sessionID, jobID string) {
	_ = l.Nudge(ctx, sessionID, anchor.WorkerMessageReceived, "", jobID, anchor.Envelope{})
}
func (l *Nudges) NudgeLegFinished(ctx context.Context, parentID string, completedAt time.Time, legID string) {
	env := anchor.Envelope{}
	if !completedAt.IsZero() {
		t := completedAt
		env.CompletedAt = &t
	}
	// The kick names the leg so a recall for omitted detail can address it.
	if id := strings.TrimSpace(legID); id != "" {
		env.Vars = map[string]any{"leg_id": id}
	}
	_ = l.Nudge(ctx, parentID, anchor.LegFinished, anchor.LegFinished, legID, env)
}
func (l *Nudges) ClearPending(sessionID string, reason api.WakeReason) {
	if l == nil {
		return
	}
	if value, ok := l.pendingQueues.LoadAndDelete(sessionID); ok {
		value.(*sessionNudgeQueue).close(reason)
	}
}
func (l *Nudges) DrainPending(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	if l.Admission.PromptExecutionActive(sessionID) || l.Turns.Active(sessionID) {
		return
	}
	drainCtx := context.WithoutCancel(ctx)
	l.releaseHeldIfClear(drainCtx, sessionID, l.sessionPendingQueue(sessionID))
	l.drainPending(drainCtx, sessionID, false)
}

func (l *Nudges) releaseHeldIfClear(ctx context.Context, sessionID string, q *sessionNudgeQueue) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if l.Waits.isExplicitlyStopped(sessionID) {
		return
	}
	if l.Waits.hasActiveGenuineHold(ctx, sessionID) {
		return
	}
	l.Waits.clearStaleGenuineHoldSleep(ctx, sessionID)
	held, _ := q.release(&q.held, func(item *pendingLoopWake) {
		seq := l.nextSequence()
		item.seq = seq
		if l.outcomes != nil {
			item.ticket = l.outcomes.For(sessionID).Receive(ctx, sessionID, seq, string(item.wake))
		}
	})
	for _, item := range held {
		l.deliverNudge(ctx, sessionID, item)
	}
}

func (l *Nudges) holdWakeUntilRelease(ctx context.Context, sessionID string, d pendingLoopWake, holdReason api.WakeReason) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if d.seq == 0 {
		d.seq = l.nextSequence()
	}
	if !d.dedupKey.active() {
		runID := d.runID
		if runID == "" {
			runID = l.Facts.activeRunID(ctx, sessionID)
		}
		d.dedupKey = buildWakeDedupKey(sessionID, runID, d.wake, d.legID, d.completingJobID, d.leaseID, d.env)
	}
	q := d.queue
	if q == nil {
		q = l.sessionPendingQueue(sessionID)
	}
	q.holdForRelease(d, holdReason)
}
func (l *Nudges) notifyLoopQuiescent(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	if !l.Turns.hostTurnBlocked(ctx, sessionID) {
		// An unreadable worker cycle can itself be the reason for the recheck.
		if l.HasPendingLoopWakes(sessionID) || (!l.takeSettlementCheck(sessionID) && !l.Cycles.workerCycleIdle(ctx, sessionID, "")) {
			return
		}
	}
	if notify := l.loopDeps().OnLoopQuiescent; notify != nil {
		notify(ctx, sessionID)
	}
}
func (l *Nudges) Pending(sessionID string) (anchor.ID, bool) {
	if l == nil {
		return "", false
	}
	pending, ok := l.sessionPendingQueue(sessionID).peek()
	return pending.wake, ok
}
func (l *Nudges) sessionPendingQueue(sessionID string) *sessionNudgeQueue {
	if v, ok := l.pendingQueues.Load(sessionID); ok {
		return v.(*sessionNudgeQueue)
	}
	q := &sessionNudgeQueue{}
	actual, _ := l.pendingQueues.LoadOrStore(sessionID, q)
	return actual.(*sessionNudgeQueue)
}
func (l *Nudges) enqueuePending(sessionID string, pending pendingLoopWake) {
	q := pending.queue
	if q == nil {
		q = l.sessionPendingQueue(sessionID)
	}
	q.push(pending)
}
func (l *Nudges) deferPromptWake(ctx context.Context, sessionID string, pending pendingLoopWake) {
	pending.postTurnDrain = true
	l.enqueuePending(sessionID, pending)
	// The busy owner may have released before this enqueue.
	l.schedulePendingDrain(context.WithoutCancel(ctx), sessionID, true)
}

func (l *Nudges) schedulePendingDrain(ctx context.Context, sessionID string, postTurn bool) {
	if _, draining := l.pendingDrain.Load(sessionID); draining {
		return
	}
	if l.Admission.PromptExecutionActive(sessionID) {
		return
	}
	if l.Turns.Active(sessionID) {
		return
	}
	if l.Turns.hostTurnBlocked(ctx, sessionID) {
		l.notifyLoopQuiescent(ctx, sessionID)
		return
	}
	if _, ready := l.Deliveries.waitWinner(sessionID); ready {
		l.Waits.BreakSleep(ctx, sessionID, "wait resolved", false)
		l.Deliveries.runWaitResumeAsync(ctx, sessionID)
		return
	}
	value, ok := l.pendingQueues.Load(sessionID)
	if !ok {
		l.notifyLoopQuiescent(ctx, sessionID)
		return
	}
	q := value.(*sessionNudgeQueue)
	if q.hasHeld() {
		l.releaseHeldIfClear(ctx, sessionID, q)
	}
	if _, pending := q.peek(); !pending {
		if !q.hasDeferred() || q.retry.hasPending() || l.Waits.isExplicitlyStopped(sessionID) ||
			l.Waits.hasActiveGenuineHold(ctx, sessionID) || !l.Cycles.workerCycleIdle(ctx, sessionID, "") {
			l.notifyLoopQuiescent(ctx, sessionID)
			return
		}
	}
	l.Turns.spawnAsyncTurn(ctx, sessionID, func(ctx context.Context) {
		l.drainPending(ctx, sessionID, postTurn)
	})
}

func (l *Nudges) HasPendingLoopWakes(sessionID string) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	if _, ok := l.Deliveries.waitWinner(sessionID); ok {
		return true
	}
	value, ok := l.pendingQueues.Load(sessionID)
	if !ok {
		_, draining := l.pendingDrain.Load(sessionID)
		return draining
	}
	q := value.(*sessionNudgeQueue)
	q.mu.Lock()
	defer q.mu.Unlock()
	_, draining := l.pendingDrain.Load(sessionID)
	return draining || q.hasPendingLocked() || q.retry.hasPending()
}
func (l *Nudges) drainPending(ctx context.Context, sessionID string, postTurnDrain bool) {
	if _, draining := l.pendingDrain.LoadOrStore(sessionID, struct{}{}); draining {
		return
	}
	defer func() {
		l.pendingDrain.Delete(sessionID)
		l.schedulePendingDrain(ctx, sessionID, postTurnDrain)
	}()
	for {
		if l.Turns.hostTurnBlocked(ctx, sessionID) {
			return
		}
		if _, ready := l.Deliveries.waitWinner(sessionID); ready {
			return
		}
		// Worker-cycle deferrals are reconsidered only after outcome acknowledgement.
		if admissible, err := l.Cycles.wakeAdmissionState(ctx, sessionID, ""); err == nil && admissible {
			l.flushDeferredNudges(ctx, sessionID)
		}
		q := l.sessionPendingQueue(sessionID)
		pending, ok := q.pop()
		if !ok {
			return
		}
		pending.postTurnDrain = pending.postTurnDrain || postTurnDrain
		if !l.Turns.runPromptSync(ctx, sessionID, pending) {
			return
		}
	}
}
func (l *Nudges) kickStillQueued(sessionID string, wake anchor.ID) bool {
	deps := l.loopDeps()
	if deps.HasQueuedKick == nil {
		return false
	}
	kickID := anchor.InformRender(wake)
	return kickID != "" && deps.HasQueuedKick(sessionID, kickID)
}
func (l *Nudges) dropDeferredRunningWorkerWakes(sessionID, jobID string) {
	if l == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(jobID) == "" {
		return
	}
	l.sessionPendingQueue(sessionID).removeRunningWorkerWakesForJob(jobID)
}
func (l *Nudges) deferNudge(ctx context.Context, sessionID string, d pendingLoopWake) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if d.seq == 0 {
		d.seq = l.nextSequence()
	}
	if !d.env.BatchSeqSet {
		live := l.Policy.coordinatorBatchState(ctx, sessionID)
		if live.Seq > 0 {
			d.env.BatchSeq = live.Seq
			d.env.BatchSeqSet = true
		}
	}
	q := d.queue
	if q == nil {
		q = l.sessionPendingQueue(sessionID)
	}
	q.deferWorker(d)
}

func (l *Nudges) flushDeferredNudges(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	q := l.sessionPendingQueue(sessionID)
	items, queued := q.release(&q.deferred, nil)
	if queued {
		l.schedulePendingDrain(ctx, sessionID, true)
	}
	for _, d := range items {
		l.deliverNudge(ctx, sessionID, d)
	}
}
func (l *Nudges) flushDeferredWhenWorkerCycleIdle(ctx context.Context, sessionID, completingJobID string) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if admissible, err := l.Cycles.wakeAdmissionState(ctx, sessionID, completingJobID); err != nil || !admissible {
		return
	}
	l.flushDeferredNudges(ctx, sessionID)
}

const defaultMaxUnchangedContinuations = 2

type settlementContinuationKey struct {
	runID                string
	intentID             string
	workerGen            int64
	progressVersion      int64
	openRequiredProgress bool
	unaccounted          bool
	unresolvedOverlays   bool
	askingDecisions      bool
	actionablePrereqs    bool
}

type settlementContinuationState struct {
	key      settlementContinuationKey
	count    int
	reported bool
}

func (l *Nudges) ResetSettlement(sessionID string) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	if value, ok := l.pendingQueues.Load(sessionID); ok {
		q := value.(*sessionNudgeQueue)
		q.mu.Lock()
		q.continuation = settlementContinuationState{}
		q.mu.Unlock()
		l.resetReadRetryAttempts(sessionID)
	}
}

// No successor owns settlement until its prompt begins.
func (l *Nudges) scheduleSettlementContinuation(
	ctx context.Context,
	sessionID string,
	facts TurnSettlementFacts,
	elig workeroutcomes.EligibilityInputs,
) UserTurnContinuation {
	if l.Turns.loopDeps().RunPrompt == nil {
		return UserTurnContinues
	}
	if l.Waits.isExplicitlyStopped(sessionID) {
		return UserTurnSettled
	}
	pending := newSettlementWake(strings.TrimSpace(facts.RunID))
	q := l.sessionPendingQueue(sessionID)
	pending.queue = q
	state, reason, err := l.Admission.decision(ctx, sessionID, planContinuation)
	if reason == api.WakeReasonLookupFailed {
		return l.retrySettlementRead(ctx, sessionID, &pending, err)
	}
	pending.raisedAt = l.Waits.nowUTC()
	q.mu.Lock()
	if q.closed != "" {
		q.mu.Unlock()
		return UserTurnContinues
	}
	if state != "" {
		q.mu.Unlock()
		return UserTurnSettled
	}
	key := settlementContinuationKey{
		runID:                pending.runID,
		intentID:             strings.TrimSpace(facts.IntentID),
		workerGen:            elig.WorkerGeneration,
		progressVersion:      facts.ProgressVersion,
		openRequiredProgress: facts.OpenRequiredProgress,
		unaccounted:          elig.Obligations.HasUnaccountedResults,
		unresolvedOverlays:   elig.Obligations.HasUnresolvedOverlays,
		askingDecisions:      elig.Obligations.HasAskingDecisions,
		actionablePrereqs:    elig.Obligations.HasActionablePrerequisites,
	}
	st := &q.continuation
	if st.key != key {
		*st = settlementContinuationState{key: key}
	}
	if st.count >= defaultMaxUnchangedContinuations {
		reported := st.reported
		st.reported = true
		q.mu.Unlock()
		if reported {
			return UserTurnSettled
		}
		slog.WarnContext(ctx, "settlement continuation allowance exhausted",
			"component", loopLogComponent,
			"session_id", sessionID,
			"run_id", key.runID,
			"worker_generation", key.workerGen,
			"progress_version", key.progressVersion,
		)
		return UserTurnContinuationExhausted
	}
	st.count++
	pending.seq = l.nextSequence()
	if l.outcomes != nil {
		pending.ticket = l.outcomes.For(sessionID).Receive(ctx, sessionID, pending.seq, string(pending.wake))
	}
	q.pushLocked(pending)
	q.mu.Unlock()
	l.schedulePendingDrain(context.WithoutCancel(ctx), sessionID, true)
	return UserTurnSettleOnQuiescence
}

func (l *Nudges) retrySettlementRead(ctx context.Context, sessionID string, pending *pendingLoopWake, err error) UserTurnContinuation {
	switch l.scheduleReadRetry(ctx, sessionID, pending, err, nil) {
	case readRetryScheduled:
		return UserTurnSettleOnQuiescence
	case readRetryExhausted:
		return UserTurnReadFailed
	default:
		return UserTurnContinues
	}
}

func newSettlementWake(runID string) pendingLoopWake {
	return pendingLoopWake{
		wake:                   anchor.LoopWake,
		inform:                 anchor.LoopWake,
		runID:                  runID,
		postTurnDrain:          true,
		settlementContinuation: true,
	}
}

func (l *Nudges) nextSequence() uint64 { return l.nudgeSeq.Add(1) }

func kickSubject(inform anchor.ID, legID, completingJobID string) string {
	if inform == anchor.WorkerTaskFinished {
		if jobID := strings.TrimSpace(completingJobID); jobID != "" {
			return jobID
		}
	}
	return legID
}
