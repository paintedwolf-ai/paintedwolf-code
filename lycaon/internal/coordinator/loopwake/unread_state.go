package loopwake

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

// unreadState holds what a session's state could not be read for: its wakes,
// and a settlement that only has to be checked again. They are judged anew when
// the queue's pass asks the store.
type unreadState struct {
	mu      sync.Mutex
	pending []pendingLoopWake
	recheck bool
	// waiting holds from the failed read until the next pass.
	waiting bool
	// expected holds while the store may still answer for one of them. State
	// that needs repair keeps its wake but does not keep the session busy.
	expected     bool
	inFlight     int
	stopped      bool
	cancelReason api.WakeReason
	// reported holds once the person was told that the state needs repair.
	reported bool
}

// NeedsRepair reports whether asking the store again cannot answer: a stored
// value does not decode, a worker's workspace waits to be recovered, or the
// host has no worker state to read.
func NeedsRepair(err error) bool {
	if unknown, ok := workeroutcomes.IsReadUnknown(err); ok &&
		(unknown.Kind == workeroutcomes.ReadUnknownRecoveryRequired || unknown.Kind == workeroutcomes.ReadUnknownMissingDependencies) {
		return true
	}
	return db.IsDamaged(err)
}

// holdUnread keeps a wake whose state could not be read. The person hears of
// state that needs repair, and of a turn that does not begin when it is asked
// for again; the wake stays held for when it can.
func (l *Nudges) holdUnread(ctx context.Context, sessionID string, wake pendingLoopWake, cause error) {
	repair := NeedsRepair(cause) || wake.unbegun > 1 && !passes(cause)
	if !l.hold(sessionID, &wake, !repair) {
		return
	}
	slog.WarnContext(ctx, "a wake is held until its state can be read",
		"component", loopLogComponent, "session_id", sessionID, "wake", wake.wake, "needs_repair", repair, "error", cause)
	if !repair {
		return
	}
	st := &l.sessionPendingQueue(strings.TrimSpace(sessionID)).unread
	st.mu.Lock()
	reported := st.reported
	st.reported = true
	st.mu.Unlock()
	if report := l.loopDeps().OnStateNeedsRepair; report != nil && !reported {
		report(context.WithoutCancel(ctx), strings.TrimSpace(sessionID), cause)
	}
}

// RetrySettlementCheck repeats the settlement decision without starting another prompt.
func (l *Nudges) RetrySettlementCheck(sessionID string, cause error) UserTurnContinuation {
	return l.retrySettlementRead(sessionID, nil, cause)
}

// holdSettlement holds the settlement of a turn that has ended. A turn that
// reported a blocker needs only the check; any other may still have work to do.
func (l *Nudges) holdSettlement(sessionID string, facts TurnSettlementFacts, cause error) UserTurnContinuation {
	if l == nil || (l.Turns.loopDeps().RunPrompt == nil && l.loopDeps().OnStateNeedsRepair == nil) {
		return UserTurnContinues
	}
	if facts.ReportedBlocker {
		return l.RetrySettlementCheck(sessionID, cause)
	}
	pending := newSettlementWake(facts.RunID)
	return l.retrySettlementRead(sessionID, &pending, cause)
}

// retrySettlementRead holds a settlement whose state could not be read. The
// caller settles the turn itself if the state needs repair.
func (l *Nudges) retrySettlementRead(sessionID string, wake *pendingLoopWake, cause error) UserTurnContinuation {
	switch {
	case NeedsRepair(cause):
		return UserTurnReadFailed
	case l.hold(sessionID, wake, true):
		return UserTurnSettleOnQuiescence
	default:
		return UserTurnContinues
	}
}

// hold reports false when the session no longer takes wakes. expected says that
// the store may still answer.
func (l *Nudges) hold(sessionID string, wake *pendingLoopWake, expected bool) bool {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return false
	}
	q := l.sessionPendingQueue(sessionID)
	if wake != nil && wake.queue != nil {
		q = wake.queue
	}
	st := &q.unread
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.stopped {
		if wake != nil {
			wake.ticket.Record(api.WakeStateDropped, st.cancelReason, "", "")
		}
		return false
	}
	st.waiting = true
	st.expected = st.expected || expected
	if wake == nil {
		st.recheck = true
		return true
	}
	held := *wake
	held.queue = q
	if held.seq == 0 {
		held.seq = l.nextSequence()
	}
	if !held.alreadyPending(st.pending) {
		held.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", "")
		st.pending = append(st.pending, held)
	}
	return true
}

// askAgain judges every held wake against the store as it is now.
func (l *Nudges) askAgain(ctx context.Context) {
	l.pendingQueues.Range(func(key, value any) bool {
		sessionID, q := key.(string), value.(*sessionNudgeQueue)
		l.deliverUnread(context.WithoutCancel(ctx), sessionID, &q.unread)
		l.drainStranded(context.WithoutCancel(ctx), sessionID, q)
		return true
	})
}

// drainStranded goes on with wakes whose drain stopped at a read that failed.
func (l *Nudges) drainStranded(ctx context.Context, sessionID string, q *sessionNudgeQueue) {
	_, ready := q.peek()
	if !ready && !q.hasDeferred() || l.Turns.Active(sessionID) || l.Admission.PromptExecutionActive(sessionID) || l.Turns.hostTurnBlocked(ctx, sessionID) {
		return
	}
	if ready {
		l.schedulePendingDrain(ctx, sessionID, true)
		return
	}
	l.flushDeferredWhenWorkerCycleIdle(ctx, sessionID, "")
}

func (l *Nudges) deliverUnread(ctx context.Context, sessionID string, st *unreadState) {
	finish, open := l.lifetimes.enter(sessionID)
	if !open {
		return
	}
	defer finish()
	st.mu.Lock()
	if !st.waiting || st.stopped {
		st.mu.Unlock()
		return
	}
	batch := st.pending
	st.waiting, st.expected, st.pending = false, false, nil
	st.inFlight++
	st.mu.Unlock()
	for _, wake := range batch {
		st.mu.Lock()
		stopped, reason := st.stopped, st.cancelReason
		st.mu.Unlock()
		if stopped {
			wake.ticket.Record(api.WakeStateDropped, reason, "", "")
			continue
		}
		l.deliverNudge(ctx, sessionID, wake)
	}
	st.mu.Lock()
	st.inFlight--
	quiet := !st.stopped && st.inFlight == 0 && !st.expected
	if quiet && !st.waiting {
		st.reported = false
	}
	st.mu.Unlock()
	l.schedulePendingDrain(ctx, sessionID, false)
	if quiet {
		l.notifyLoopQuiescent(ctx, sessionID)
	}
}

func (l *Nudges) takeSettlementCheck(sessionID string) bool {
	value, ok := l.pendingQueues.Load(sessionID)
	if !ok {
		return false
	}
	st := &value.(*sessionNudgeQueue).unread
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.recheck || st.stopped || st.expected || st.inFlight > 0 {
		return false
	}
	st.recheck = false
	return true
}

// hasPending reports whether an answer of the store can still start a turn.
func (st *unreadState) hasPending() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.expected || st.inFlight > 0
}

// actionabilityUnread names what kept a wake from being judged: what the policy
// could not read, or the state of the workers.
func (l *Nudges) actionabilityUnread(ctx context.Context, sessionID string, unread error) error {
	if unread != nil {
		return fmt.Errorf("host wake actionability: %w", unread)
	}
	if _, err := l.Cycles.wakeAdmissionState(ctx, sessionID, ""); err != nil {
		return fmt.Errorf("host wake actionability: %w", err)
	}
	return errors.New("host wake actionability lookup failed")
}

// AskAgain asks the store for all it could not take or answer: the endings of
// waits and their delivery, what their watches saw, and the wakes whose state
// could not be read.
func (l *WaitSubscriptions) AskAgain(ctx context.Context) {
	if watches := l.WatchStore(); watches != nil {
		watches.AskAgain(ctx)
	}
	l.recordEndings(ctx)
	l.Deliveries.askAgain(ctx)
	l.Nudges.askAgain(ctx)
}

// RecordOrHold tells the session's waits and watches of something that
// happened, again at each pass until what it needs can be read.
func (l *WaitSubscriptions) RecordOrHold(ctx context.Context, h watch.Happening) {
	if watches := l.WatchStore(); watches != nil {
		watches.RecordOrHold(ctx, h)
		return
	}
	_ = h.Record(ctx)
}

// recheckRecoveredWait judges a recovered wait on all workers whose state could
// not be read. State that needs repair ends the wait as unknown.
func (l *WaitSubscriptions) recheckRecoveredWait(ctx context.Context, sessionID string, pending pendingLoopWake) {
	store, lease := l.durableWaitStore(), *pending.recoveredWait
	if store == nil {
		return
	}
	triggers, _ := triggersFromConditions(lease.Conditions)
	err := stepRecoveredWholeSetRecheck(ctx, l, store, lease, triggers)
	if err == nil {
		return
	}
	if !NeedsRepair(err) {
		l.Nudges.hold(sessionID, &pending, true)
		return
	}
	slog.ErrorContext(ctx, "a recovered wait cannot be judged until its worker state is repaired",
		"component", loopLogComponent, "session_id", sessionID, "lease_id", lease.ID, "error", err)
	trigger := WaitTriggerAllWorkersIdle
	if !waitSubscribesAllWorkersIdle(triggers) {
		trigger = WaitTriggerNextWorkerDone
	}
	winner := awaitstore.Condition{
		Kind: string(trigger), Outcome: awaitstore.Outcome(workeroutcomes.WaitInterruptUnknown),
		Code: workerStateUnknownCode, Report: l.waitReports.RecoveryRequired,
	}
	l.end(ctx, &waitEnding{lease: lease, status: "resolved", winner: winner, settled: func(ctx context.Context, answer waitAnswer) {
		if answer.won {
			l.resumeResolvedLease(ctx, lease, winner, nil)
		}
	}})
}
