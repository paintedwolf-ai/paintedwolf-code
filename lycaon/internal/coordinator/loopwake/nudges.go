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
	"github.com/lycaon/lycaon/pkg/api"
)

type NudgesDeps struct {
	BoardWillForceInject    func(ctx context.Context, sess *api.Session, run api.CoordinatorRunContext) bool
	CoordinatorFrame        inject.CoordinatorTurnFrameSource
	GetSession              func(ctx context.Context, sessionID string) (*api.Session, error)
	HasQueuedKick           func(sessionID, kickID string) bool
	OnLoopQuiescent         func(ctx context.Context, sessionID string)
	OnReadRecoveryExhausted func(ctx context.Context, sessionID string, err error)
	OnSettlementBlocked     func(ctx context.Context, sessionID, reason string)
	QueueInform             func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope)
}
type Nudges struct {
	lifetimes               wakeLifetimes
	outcomes                *actionoutcome.Sessions
	depsMu                  sync.RWMutex
	deps                    NudgesDeps
	pendingDrain            sync.Map
	pendingQueues           sync.Map
	settlementContinuations sync.Map // sessionID -> *settlementContinuationState

	kickDedup            sync.Map
	retryTimers          sync.Map // sessionID -> *completionRetryState
	retryBaseDelay       time.Duration
	maxReadRetryAttempts int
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
	return l.nudgeNow(ctx, sessionID, wake, inform, legID, "", env)
}
func (l *Nudges) NudgeAfterWorkerJobTerminal(
	ctx context.Context,
	sessionID, completingJobID string,
	wake, inform anchor.ID,
	legID string,
	env anchor.Envelope,
) *actionoutcome.Ticket {
	return l.nudgeNow(ctx, sessionID, wake, inform, legID, completingJobID, env)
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

func (l *Nudges) nudgeNow(
	ctx context.Context,
	sessionID string,
	wake, inform anchor.ID,
	legID, completingJobID string,
	env anchor.Envelope,
) *actionoutcome.Ticket {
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
	pending := pendingLoopWake{queue: q, ticket: ticket, wake: wake, inform: inform, legID: legID, completingJobID: completingJobID, env: env, seq: seq, raisedAt: l.Waits.nowUTC()}
	if wake == anchor.PhaseAdvanced {
		if run, _, ok := l.Facts.activeRunAndVars(ctx, sessionID); ok && run != nil {
			pending.runID, pending.revision = run.ID, run.Revision
		}
	} else {
		pending.runID = l.Facts.activeRunID(ctx, sessionID)
	}
	pending.dedupKey = buildWakeDedupKey(sessionID, pending.runID, wake, legID, completingJobID, pending.leaseID, env)
	l.deliverNudge(ctx, sessionID, pending)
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
	if status, ok := env.Vars["status"].(string); ok && strings.TrimSpace(status) != "" {
		outcome += ":" + strings.TrimSpace(status)
	}
	return wakeDedupKey{
		owner:   strings.TrimSpace(sessionID),
		runID:   strings.TrimSpace(runID),
		jobID:   jobID,
		outcome: outcome,
		leaseID: strings.TrimSpace(leaseID),
	}
}

func (l *Nudges) deliverNudge(ctx context.Context, sessionID string, pending pendingLoopWake) {
	ticket, finishClaim := pending.ticket.Attempt()
	pending.ticket = ticket
	defer finishClaim()
	wake, inform, legID, completingJobID, env := pending.wake, pending.inform, pending.legID, pending.completingJobID, pending.env
	if l.Waits.isExplicitlyStopped(sessionID) {
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonUserStopped, "", "")
		return
	}
	if pending.recoverOwedOnRetry {
		if err := recoverOwedWorkerWakesForSession(ctx, l.Subscriptions, l.Subscriptions.durableWaitStore(), sessionID); err != nil {
			l.deferForReadRetry(ctx, sessionID, pending, err)
			return
		}
		pending.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", "")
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
	runID := l.Facts.activeRunID(ctx, sessionID)
	state, reason, _ := l.Admission.decision(ctx, sessionID)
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
			if reason == api.WakeReasonLookupFailed && (wake == anchor.WorkerTaskFinished || wake == anchor.LegFinished || strings.TrimSpace(completingJobID) != "") {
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
	dedupLegID := kickDedupLegID(inform, legID, completingJobID)
	shouldKick := !pending.informHandled && inform != "" && !l.recentKick(sessionID, runID, dedupLegID, wake)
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
		emitEnv.Subject = dedupLegID
		if liveBatch.Seq > 0 {
			emitEnv.BatchSeq = liveBatch.Seq
			emitEnv.BatchSeqSet = true
		}
		deps.QueueInform(ctx, sessionID, inform, emitEnv)
		l.markKick(sessionID, runID, dedupLegID, wake)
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
	l.cancelReadRetry(sessionID, reason)
	l.resetSettlementContinuations(sessionID)
	if value, ok := l.pendingQueues.LoadAndDelete(sessionID); ok {
		value.(*sessionNudgeQueue).close(reason)
	}
}
func (l *Nudges) DrainPending(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	drainCtx := context.WithoutCancel(ctx)
	l.releaseHeldIfClear(drainCtx, sessionID)
	l.drainPending(drainCtx, sessionID, false)
}

func (l *Nudges) releaseHeldIfClear(ctx context.Context, sessionID string) {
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
	q := l.sessionPendingQueue(sessionID)
	if !q.hasHeld() {
		return
	}
	held := q.drainHeld()
	for _, item := range held {
		seq := l.nextSequence()
		item.seq = seq
		if l.outcomes != nil {
			item.ticket = l.outcomes.For(sessionID).Receive(ctx, sessionID, seq, string(item.wake))
		}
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
	if l == nil || (!l.Turns.hostTurnBlocked(ctx, sessionID) && (l.HasPendingLoopWakes(sessionID) || !l.Cycles.workerCycleIdle(ctx, sessionID, ""))) {
		return
	}
	if notify := l.loopDeps().OnLoopQuiescent; notify != nil {
		notify(ctx, sessionID)
	}
}
func (l *Nudges) recentKick(sessionID, runID, legID string, wake anchor.ID) bool {
	if strings.TrimSpace(runID) == "" {
		return false
	}
	key := loopKickKey{sessionID: sessionID, runID: runID, legID: legID, wake: wake}
	if v, ok := l.kickDedup.Load(key); ok {
		if stamp, ok := v.(loopKickStamp); ok && time.Since(stamp.at) < 30*time.Second {
			return true
		}
	}
	return false
}
func (l *Nudges) markKick(sessionID, runID, legID string, wake anchor.ID) {
	if strings.TrimSpace(runID) == "" {
		return
	}
	key := loopKickKey{sessionID: sessionID, runID: runID, legID: legID, wake: wake}
	l.kickDedup.Store(key, loopKickStamp{at: time.Now().UTC()})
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
		l.Waits.breakSleep(ctx, sessionID, "wait resolved", false)
		l.Deliveries.runWaitResumeAsync(ctx, sessionID)
		return
	}
	if l.sessionPendingQueue(sessionID).hasHeld() && !l.Waits.hasActiveGenuineHold(ctx, sessionID) {
		l.releaseHeldIfClear(ctx, sessionID)
	}
	if _, pending := l.sessionPendingQueue(sessionID).peek(); !pending {
		l.notifyLoopQuiescent(ctx, sessionID)
		return
	}
	l.Turns.spawnAsyncTurn(ctx, sessionID, func(ctx context.Context) {
		l.drainPending(ctx, sessionID, postTurn)
	})
}
func (l *Nudges) HasPendingLoopWakes(sessionID string) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	if _, draining := l.pendingDrain.Load(sessionID); draining {
		return true
	}
	if _, ok := l.Deliveries.waitWinner(sessionID); ok {
		return true
	}
	if _, ok := l.Pending(sessionID); ok {
		return true
	}
	if l.hasReadRetryPending(sessionID) {
		return true
	}
	return l.sessionPendingQueue(sessionID).hasDeferred()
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

const (
	defaultReadRetryBaseDelay   = 50 * time.Millisecond
	maxReadRetryDelay           = 2 * time.Second
	defaultMaxReadRetryAttempts = 5
)

type completionRetryState struct {
	mu               sync.Mutex
	timer            *time.Timer
	armed            bool
	inFlight         int
	episode          uint64
	exhaustedEpisode uint64
	attempt          int
	stopped          bool
	cancelReason     api.WakeReason
	lastErr          error
	pending          []pendingLoopWake
}

// deferForReadRetry preserves a wake after a transient live-state read failure
// in an episode-scoped retry buffer (separate from ordinary worker-cycle
// deferrals) and schedules a bounded-backoff automatic retry. On exhaustion, it
// drops only the failed episode's wakes (including in-flight siblings from the
// same batch), fires OnReadRecoveryExhausted once, preserves unrelated worker
// deferrals, and allows a later independent wake to open a new recovery episode.
func (l *Nudges) deferForReadRetry(ctx context.Context, sessionID string, d pendingLoopWake, causeErr error) {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return
	}
	if d.wake == "" {
		return
	}
	if d.seq == 0 {
		d.seq = l.nextSequence()
	}
	retryCtx := context.WithoutCancel(ctx)
	var st *completionRetryState
	if d.retryState != nil {
		st = d.retryState
	} else {
		val, _ := l.retryTimers.LoadOrStore(sessionID, &completionRetryState{})
		st = val.(*completionRetryState)
		d.retryState = st
	}
	st.mu.Lock()
	if causeErr != nil {
		st.lastErr = causeErr
	}
	if st.stopped {
		cancelReason := st.cancelReason
		if cancelReason == "" {
			cancelReason = api.WakeReasonTurnSettled
		}
		st.mu.Unlock()
		d.ticket.Record(api.WakeStateDropped, cancelReason, "", "")
		return
	}
	if d.retryEpisode != 0 && d.retryEpisode <= st.exhaustedEpisode {
		st.mu.Unlock()
		d.ticket.Record(api.WakeStateDropped, api.WakeReasonLookupFailed, "", "")
		return
	}
	maxAttempts := l.effectiveMaxReadRetryAttempts()
	if d.retryEpisode == 0 {
		if st.episode == 0 || (st.episode == st.exhaustedEpisode && !st.armed && len(st.pending) == 0) {
			st.episode++
			st.attempt = 0
			st.lastErr = causeErr
		}
		d.retryEpisode = st.episode
	}
	if !st.armed && st.attempt >= maxAttempts {
		st.exhaustedEpisode = st.episode
		lastErr := st.lastErr
		attempts := st.attempt
		dropped := st.pending
		st.pending = nil
		dropped = append(dropped, d)
		st.mu.Unlock()
		for _, item := range dropped {
			item.ticket.Record(api.WakeStateDropped, api.WakeReasonLookupFailed, "", "")
		}
		slog.WarnContext(retryCtx, "worker state read recovery exhausted; surfacing recoverable host failure",
			"component", loopLogComponent,
			"session_id", sessionID,
			"attempts", attempts,
			"error", lastErr,
		)
		if onExhausted := l.loopDeps().OnReadRecoveryExhausted; onExhausted != nil {
			onExhausted(retryCtx, sessionID, lastErr)
		}
		return
	}
	// Deduplicate identical owed wakes within the same retry buffer.
	dup := false
	if d.dedupKey.active() {
		for _, existing := range st.pending {
			if existing.dedupKey == d.dedupKey {
				dup = true
				break
			}
		}
	}
	if dup {
		st.mu.Unlock()
		d.ticket.Record(api.WakeStateDropped, api.WakeReasonTurnSettled, "", d.leaseID)
		return
	}
	d.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", "")
	st.pending = append(st.pending, d)
	if st.armed {
		st.mu.Unlock()
		return
	}
	base := l.retryBaseDelay
	if base <= 0 {
		base = defaultReadRetryBaseDelay
	}
	delay := base
	for i := 0; i < st.attempt && delay < maxReadRetryDelay; i++ {
		delay *= 2
		if delay > maxReadRetryDelay {
			delay = maxReadRetryDelay
		}
	}
	st.attempt++
	st.armed = true
	st.timer = time.AfterFunc(delay, func() {
		finish, open := l.lifetimes.enter(sessionID)
		if !open {
			return
		}
		defer finish()
		st.mu.Lock()
		st.armed = false
		st.timer = nil
		stopped := st.stopped
		batch := st.pending
		st.pending = nil
		if !stopped {
			st.inFlight++
		}
		st.mu.Unlock()
		if stopped {
			cancelReason := st.cancelReason
			if cancelReason == "" {
				cancelReason = api.WakeReasonTurnSettled
			}
			for _, item := range batch {
				item.ticket.Record(api.WakeStateDropped, cancelReason, "", "")
			}
			return
		}
		for _, item := range batch {
			st.mu.Lock()
			itemStopped := st.stopped
			cancelReason := st.cancelReason
			exhausted := item.retryEpisode != 0 && item.retryEpisode <= st.exhaustedEpisode
			st.mu.Unlock()
			if itemStopped {
				if cancelReason == "" {
					cancelReason = api.WakeReasonTurnSettled
				}
				item.ticket.Record(api.WakeStateDropped, cancelReason, "", "")
				continue
			}
			if exhausted {
				item.ticket.Record(api.WakeStateDropped, api.WakeReasonLookupFailed, "", "")
				continue
			}
			l.deliverNudge(retryCtx, sessionID, item)
		}
		l.schedulePendingDrain(retryCtx, sessionID, false)
		st.mu.Lock()
		st.inFlight--
		quiesceCheck := !st.stopped && st.inFlight == 0 && !st.armed && len(st.pending) == 0
		st.mu.Unlock()
		if quiesceCheck {
			l.notifyLoopQuiescent(retryCtx, sessionID)
		}
	})
	st.mu.Unlock()
}

func (l *Nudges) effectiveMaxReadRetryAttempts() int {
	if l != nil && l.maxReadRetryAttempts > 0 {
		return l.maxReadRetryAttempts
	}
	return defaultMaxReadRetryAttempts
}

func (l *Nudges) hasReadRetryPending(sessionID string) bool {
	if l == nil {
		return false
	}
	val, ok := l.retryTimers.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	st := val.(*completionRetryState)
	st.mu.Lock()
	has := st.armed || len(st.pending) > 0 || st.inFlight > 0
	st.mu.Unlock()
	return has
}

func (l *Nudges) readRetryArmed(sessionID string) bool {
	if l == nil {
		return false
	}
	val, ok := l.retryTimers.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	st := val.(*completionRetryState)
	st.mu.Lock()
	armed := st.armed
	st.mu.Unlock()
	return armed
}

func (l *Nudges) resetReadRetryAttempts(sessionID string) {
	if l == nil {
		return
	}
	val, ok := l.retryTimers.Load(strings.TrimSpace(sessionID))
	if !ok {
		return
	}
	st := val.(*completionRetryState)
	st.mu.Lock()
	if !st.armed && len(st.pending) == 0 {
		st.attempt = 0
		st.lastErr = nil
	}
	st.mu.Unlock()
}

func (l *Nudges) cancelReadRetry(sessionID string, reason api.WakeReason) {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return
	}
	if reason == "" {
		reason = api.WakeReasonTurnSettled
	}
	if val, ok := l.retryTimers.LoadAndDelete(sessionID); ok {
		st := val.(*completionRetryState)
		st.mu.Lock()
		st.stopped = true
		st.cancelReason = reason
		st.armed = false
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		dropped := st.pending
		st.pending = nil
		st.mu.Unlock()
		for _, item := range dropped {
			item.ticket.Record(api.WakeStateDropped, reason, "", "")
		}
	}
}
func (l *Nudges) flushDeferredNudges(ctx context.Context, sessionID string) {
	if l == nil {
		return
	}
	items := l.sessionPendingQueue(sessionID).drainDeferred()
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
	mu    sync.Mutex
	key   settlementContinuationKey
	count int
}

func (l *Nudges) canAdmitHostContinuation(_ context.Context, sessionID string) bool {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return false
	}
	if l.Waits.isExplicitlyStopped(sessionID) {
		return false
	}
	return l.Turns != nil && l.Turns.loopDeps().RunPrompt != nil
}

func (l *Nudges) resetSettlementContinuations(sessionID string) {
	if l == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	l.settlementContinuations.Delete(strings.TrimSpace(sessionID))
}

// scheduleSettlementContinuation schedules a bounded tool-capable continuation
// turn when a turn is ineligible to settle and no live worker/lease/hold owns
// the next wake. After two consecutive continuations on the exact same
// unchanged state, it surfaces bounded honest blockage instead of looping.
func (l *Nudges) scheduleSettlementContinuation(
	ctx context.Context,
	sessionID string,
	facts TurnSettlementFacts,
	elig workeroutcomes.EligibilityInputs,
) bool {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return false
	}
	key := settlementContinuationKey{
		runID:                strings.TrimSpace(facts.RunID),
		intentID:             strings.TrimSpace(facts.IntentID),
		workerGen:            elig.WorkerGeneration,
		progressVersion:      facts.ProgressVersion,
		openRequiredProgress: facts.OpenRequiredProgress,
		unaccounted:          elig.Obligations.HasUnaccountedResults,
		unresolvedOverlays:   elig.Obligations.HasUnresolvedOverlays,
		askingDecisions:      elig.Obligations.HasAskingDecisions,
		actionablePrereqs:    elig.Obligations.HasActionablePrerequisites,
	}
	val, _ := l.settlementContinuations.LoadOrStore(sessionID, &settlementContinuationState{})
	st := val.(*settlementContinuationState)
	st.mu.Lock()
	if st.key != key {
		st.key = key
		st.count = 0
	}
	if st.count >= defaultMaxUnchangedContinuations {
		st.mu.Unlock()
		slog.WarnContext(ctx, "settlement continuation allowance exhausted; surfacing honest blockage",
			"component", loopLogComponent,
			"session_id", sessionID,
			"run_id", key.runID,
			"worker_generation", key.workerGen,
			"progress_version", key.progressVersion,
		)
		if onBlocked := l.loopDeps().OnSettlementBlocked; onBlocked != nil {
			onBlocked(ctx, sessionID, "bounded_continuation_exhausted")
		}
		return false
	}
	st.count++
	st.mu.Unlock()

	q := l.sessionPendingQueue(sessionID)
	seq := l.nextSequence()
	var ticket *actionoutcome.Ticket
	if l.outcomes != nil {
		ticket = l.outcomes.For(sessionID).Receive(ctx, sessionID, seq, string(anchor.LoopWake))
	}
	pending := pendingLoopWake{
		queue:         q,
		ticket:        ticket,
		wake:          anchor.LoopWake,
		inform:        anchor.LoopWake,
		runID:         key.runID,
		seq:           seq,
		raisedAt:      l.Waits.nowUTC(),
		postTurnDrain: true,
	}
	l.enqueuePending(sessionID, pending)
	l.schedulePendingDrain(context.WithoutCancel(ctx), sessionID, true)
	return true
}

func (l *Nudges) nextSequence() uint64 { return l.nudgeSeq.Add(1) }

type loopKickKey struct {
	sessionID string
	runID     string
	legID     string
	wake      anchor.ID
}
type loopKickStamp struct {
	at time.Time
}

func kickDedupLegID(inform anchor.ID, legID, completingJobID string) string {
	if inform == anchor.WorkerTaskFinished {
		if jobID := strings.TrimSpace(completingJobID); jobID != "" {
			return jobID
		}
	}
	return legID
}
