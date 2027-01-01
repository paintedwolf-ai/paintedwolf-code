package loopwake

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

const (
	defaultReadRetryBaseDelay   = 50 * time.Millisecond
	maxReadRetryDelay           = 2 * time.Second
	defaultMaxReadRetryAttempts = 5
)

type completionRetryState struct {
	mu               sync.Mutex
	timer            *time.Timer
	armed            bool
	recheck          bool
	inFlight         int
	episode          uint64
	exhaustedEpisode uint64
	attempt          int
	stopped          bool
	cancelReason     api.WakeReason
	lastErr          error
	pending          []pendingLoopWake
}

func (l *Nudges) deferForReadRetry(ctx context.Context, sessionID string, d pendingLoopWake, causeErr error) {
	l.scheduleReadRetryWithBudget(ctx, sessionID, &d, causeErr, l.loopDeps().OnReadRecoveryExhausted, true)
}

func (l *Nudges) deferForPromoteWait(ctx context.Context, sessionID string, d pendingLoopWake) {
	l.scheduleReadRetryWithBudget(ctx, sessionID, &d, nil, nil, false)
}

// stopRetryTimers ends every pending retry at host shutdown.
func (l *Nudges) stopRetryTimers() {
	if l == nil {
		return
	}
	l.retriesStopped.Store(true)
	l.pendingQueues.Range(func(_, value any) bool {
		q, ok := value.(*sessionNudgeQueue)
		if !ok || q == nil {
			return true
		}
		st := &q.retry
		st.mu.Lock()
		if !st.stopped {
			st.stopped = true
			st.cancelReason = api.WakeReasonSessionClosed
		}
		cancelReason := st.cancelReason
		st.armed = false
		st.recheck = false
		if st.timer != nil {
			st.timer.Stop()
			st.timer = nil
		}
		dropped := st.pending
		st.pending = nil
		st.mu.Unlock()
		for _, item := range dropped {
			item.ticket.Record(api.WakeStateDropped, cancelReason, "", "")
		}
		return true
	})
}

type readRetryResult uint8

const (
	readRetryDiscarded readRetryResult = iota
	readRetryScheduled
	readRetryExhausted
)

// A report read retries the settlement decision without starting another prompt.
func (l *Nudges) RetrySettlementCheck(ctx context.Context, sessionID string, cause error) UserTurnContinuation {
	return l.retrySettlementRead(ctx, sessionID, nil, cause)
}

// Settlement handles synchronous exhaustion under its own lock.
func (l *Nudges) scheduleReadRetry(ctx context.Context, sessionID string, wake *pendingLoopWake, causeErr error, onExhausted func(context.Context, string, error)) readRetryResult {
	return l.scheduleReadRetryWithBudget(ctx, sessionID, wake, causeErr, onExhausted, true)
}

func (l *Nudges) scheduleReadRetryWithBudget(ctx context.Context, sessionID string, wake *pendingLoopWake, causeErr error, onExhausted func(context.Context, string, error), consumeAttempt bool) readRetryResult {
	sessionID = strings.TrimSpace(sessionID)
	if l == nil || sessionID == "" {
		return readRetryDiscarded
	}
	var d pendingLoopWake
	if wake != nil {
		d = *wake
		if d.wake == "" {
			return readRetryDiscarded
		}
		if d.seq == 0 {
			d.seq = l.nextSequence()
		}
	}
	retryCtx := context.WithoutCancel(ctx)
	q := d.queue
	if q == nil {
		q = l.sessionPendingQueue(sessionID)
		d.queue = q
	}
	st := &q.retry
	st.mu.Lock()
	if causeErr != nil {
		st.lastErr = causeErr
	}
	// Checked under the lock so a queue created during shutdown cannot arm a timer.
	if !st.stopped && l.retriesStopped.Load() {
		st.stopped = true
		st.cancelReason = api.WakeReasonSessionClosed
	}
	if st.stopped {
		cancelReason := st.cancelReason
		st.mu.Unlock()
		d.ticket.Record(api.WakeStateDropped, cancelReason, "", "")
		return readRetryDiscarded
	}
	if d.retryEpisode != 0 && d.retryEpisode <= st.exhaustedEpisode {
		st.mu.Unlock()
		d.ticket.Record(api.WakeStateDropped, api.WakeReasonLookupFailed, "", "")
		return readRetryDiscarded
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
	if consumeAttempt && !st.armed && st.attempt >= maxAttempts {
		st.exhaustedEpisode = st.episode
		lastErr := st.lastErr
		attempts := st.attempt
		dropped := st.pending
		st.pending = nil
		st.recheck = false
		if wake != nil {
			dropped = append(dropped, d)
		}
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
		if onExhausted != nil {
			onExhausted(retryCtx, sessionID, lastErr)
		}
		return readRetryExhausted
	}
	if d.alreadyPending(st.pending) {
		st.mu.Unlock()
		return readRetryScheduled
	}
	if wake == nil {
		st.recheck = true
	} else {
		d.ticket.Record(api.WakeStateDeferred, api.WakeReasonWorkerCycle, "", "")
		st.pending = append(st.pending, d)
	}
	if st.armed {
		st.mu.Unlock()
		return readRetryScheduled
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
	if consumeAttempt {
		st.attempt++
	}
	st.armed = true
	st.timer = time.AfterFunc(delay, func() {
		l.deliverReadRetries(retryCtx, sessionID, st)
	})
	st.mu.Unlock()
	return readRetryScheduled
}

func (l *Nudges) deliverReadRetries(retryCtx context.Context, sessionID string, st *completionRetryState) {
	finish, open := l.lifetimes.enter(sessionID)
	if !open {
		return
	}
	defer finish()
	st.mu.Lock()
	st.armed = false
	st.timer = nil
	stopped := st.stopped
	cancelReason := st.cancelReason
	batch := st.pending
	st.pending = nil
	if !stopped {
		st.inFlight++
	}
	st.mu.Unlock()
	if stopped {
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
			item.ticket.Record(api.WakeStateDropped, cancelReason, "", "")
			continue
		}
		if exhausted {
			item.ticket.Record(api.WakeStateDropped, api.WakeReasonLookupFailed, "", "")
			continue
		}
		l.deliverNudge(retryCtx, sessionID, item)
	}
	st.mu.Lock()
	st.inFlight--
	quiesceCheck := !st.stopped && st.inFlight == 0 && !st.armed && len(st.pending) == 0
	st.mu.Unlock()
	l.schedulePendingDrain(retryCtx, sessionID, false)
	if quiesceCheck {
		l.notifyLoopQuiescent(retryCtx, sessionID)
	}
}

func (l *Nudges) takeSettlementCheck(sessionID string) bool {
	value, ok := l.pendingQueues.Load(sessionID)
	if !ok {
		return false
	}
	st := &value.(*sessionNudgeQueue).retry
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.recheck || st.stopped || st.armed || st.inFlight > 0 {
		return false
	}
	st.recheck = false
	return true
}

func (l *Nudges) effectiveMaxReadRetryAttempts() int {
	if l != nil && l.maxReadRetryAttempts > 0 {
		return l.maxReadRetryAttempts
	}
	return defaultMaxReadRetryAttempts
}

func (st *completionRetryState) hasPending() bool {
	st.mu.Lock()
	has := st.armed || len(st.pending) > 0 || st.inFlight > 0
	st.mu.Unlock()
	return has
}

func (l *Nudges) resetReadRetryAttempts(sessionID string) {
	if l == nil {
		return
	}
	val, ok := l.pendingQueues.Load(strings.TrimSpace(sessionID))
	if !ok {
		return
	}
	st := &val.(*sessionNudgeQueue).retry
	st.mu.Lock()
	if !st.armed && len(st.pending) == 0 {
		st.attempt = 0
		st.recheck = false
		st.lastErr = nil
	}
	st.mu.Unlock()
}
