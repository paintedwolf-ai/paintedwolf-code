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
	val, ok := l.pendingQueues.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	st := &val.(*sessionNudgeQueue).retry
	st.mu.Lock()
	has := st.armed || len(st.pending) > 0 || st.inFlight > 0
	st.mu.Unlock()
	return has
}

func (l *Nudges) readRetryArmed(sessionID string) bool {
	if l == nil {
		return false
	}
	val, ok := l.pendingQueues.Load(strings.TrimSpace(sessionID))
	if !ok {
		return false
	}
	st := &val.(*sessionNudgeQueue).retry
	st.mu.Lock()
	armed := st.armed
	st.mu.Unlock()
	return armed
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
		st.lastErr = nil
	}
	st.mu.Unlock()
}
