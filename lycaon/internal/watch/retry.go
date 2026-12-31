package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// deadlineDispatcher runs due work and keeps the outstanding deliveries
// that must survive until their retry deadline.
type deadlineDispatcher struct {
	store              *Store
	retryEventsMu      sync.Mutex
	retryEventSeq      uint64
	retryEvents        map[string]retryEventEntry
	pendingWakesMu     sync.Mutex
	pendingWorkerWakes map[string][]pendingWorkerWake
}

func (r *deadlineDispatcher) scheduleDeadlineRetry(ctx context.Context, entry DeadlineEntry, err error) {
	s := r.store
	delay := min(time.Second<<entry.failures, time.Minute)
	entry.failures = min(entry.failures+1, 6)
	entry.DueAt = s.clock.Now().UTC().Add(delay)
	s.heap.scheduleIfAbsent(entry)
	level := slog.LevelWarn
	if delay == time.Minute {
		level = slog.LevelError
	}
	// Error text may contain paths, captured evidence or SQL arguments.
	cause := fmt.Sprintf("%T", err)
	var validation *ValidationError
	if errors.As(err, &validation) {
		cause = validation.Code.String() + " " + validation.Field
	}
	slog.Log(ctx, level, "Watch deadline failed", "kind", entry.Key.Kind, "id", entry.Key.ID, "cause", cause, "retry_after", delay)
}

func (r *deadlineDispatcher) retryDeadline(ctx context.Context, entry DeadlineEntry, err error) error {
	r.scheduleDeadlineRetry(ctx, entry, err)
	return fmt.Errorf("deadline %d %s: %w", entry.Key.Kind, entry.Key.ID, err)
}

// ErrNonRetryable marks a permanent watch delivery error (such as missing
// required input) that must be logged once and not retried.
var ErrNonRetryable = errors.New("non-retryable watch error")

func isNonRetryableError(err error) bool {
	if err == nil {
		return false
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if cur == ErrNonRetryable { //nolint:errorlint // Match this node only; every joined part must be non-retryable.
			return true
		}
		if isErr, ok := cur.(interface{ Is(error) bool }); ok && isErr.Is(ErrNonRetryable) {
			return true
		}
		if joined, ok := cur.(interface{ Unwrap() []error }); ok {
			parts := joined.Unwrap()
			if len(parts) == 0 {
				return false
			}
			for _, part := range parts {
				if !isNonRetryableError(part) {
					return false
				}
			}
			return true
		}
	}
	return false
}

const eventRetryTTL = time.Hour

type retryEventEntry struct {
	id       uint64
	deadline time.Time
	fn       func(context.Context) error
}

func (r *deadlineDispatcher) scheduleEventRetry(ctx context.Context, key string, err error, fn func(context.Context) error) {
	s := r.store
	if !s.Configured() || fn == nil || err == nil {
		return
	}
	if isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch step failed with non-retryable error", "key", key, "error", err)
		return
	}
	if strings.TrimSpace(key) == "" {
		slog.WarnContext(ctx, "watch step failed without retry key", "error", err)
		return
	}
	r.retryEventsMu.Lock()
	if r.retryEvents == nil {
		r.retryEvents = make(map[string]retryEventEntry)
	}
	r.retryEventSeq++
	r.retryEvents[key] = retryEventEntry{
		id:       r.retryEventSeq,
		deadline: s.clock.Now().Add(eventRetryTTL),
		fn:       fn,
	}
	r.retryEventsMu.Unlock()
	r.scheduleDeadlineRetry(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindEventRetry, ID: key}}, err)
}

func (r *deadlineDispatcher) runEventRetry(ctx context.Context, key string) error {
	s := r.store
	r.retryEventsMu.Lock()
	entry, ok := r.retryEvents[key]
	r.retryEventsMu.Unlock()
	if !ok || entry.fn == nil {
		return nil
	}
	if !entry.deadline.IsZero() && s.clock.Now().After(entry.deadline) {
		slog.WarnContext(ctx, "dropping expired watch retry", "key", key)
		r.clearEventRetry(key, entry.id)
		return nil
	}
	if err := entry.fn(ctx); err != nil {
		if isNonRetryableError(err) {
			slog.WarnContext(ctx, "watch retry stopped on non-retryable error", "key", key, "error", err)
			r.clearEventRetry(key, entry.id)
			return nil
		}
		return err
	}
	r.clearEventRetry(key, entry.id)
	return nil
}

func (r *deadlineDispatcher) clearEventRetry(key string, id uint64) {
	if strings.TrimSpace(key) == "" {
		return
	}
	r.retryEventsMu.Lock()
	if current, ok := r.retryEvents[key]; ok && current.id == id {
		delete(r.retryEvents, key)
	}
	r.retryEventsMu.Unlock()
}

func (r *deadlineDispatcher) scheduleWatchReplay(ctx context.Context, watchID string, err error) {
	s := r.store
	if !s.Configured() || strings.TrimSpace(watchID) == "" || err == nil || isNonRetryableError(err) {
		return
	}
	r.scheduleDeadlineRetry(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindProducerReplay, ID: watchID}}, err)
}

func (r *deadlineDispatcher) scheduleWorkerNoticeRetry(ctx context.Context, watchID string, input MatchInput, err error) {
	s := r.store
	key := "worker_notice:" + watchID + ":" + input.OccurrenceID
	r.scheduleEventRetry(ctx, key, err, func(retryCtx context.Context) error {
		var state string
		qErr := s.db.QueryRowContext(retryCtx, `SELECT state FROM watch_registrations WHERE watch_id = ?`, watchID).Scan(&state)
		if errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && state != string(StateLive)) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		_, rErr := claimAndRecordSessionWatch(s, retryCtx, watchID, input)
		return rErr
	})
}

type pendingWorkerWake struct {
	parentSessionID string
	jobID           string
	status          string
	occurrenceID    string
}

func (r *deadlineDispatcher) recordPendingWorkerWake(watchID string, item pendingWorkerWake) {
	if r == nil || strings.TrimSpace(watchID) == "" || strings.TrimSpace(item.parentSessionID) == "" || strings.TrimSpace(item.jobID) == "" {
		return
	}
	r.pendingWakesMu.Lock()
	if r.pendingWorkerWakes == nil {
		r.pendingWorkerWakes = make(map[string][]pendingWorkerWake)
	}
	for _, existing := range r.pendingWorkerWakes[watchID] {
		if existing.jobID == item.jobID && existing.occurrenceID == item.occurrenceID {
			r.pendingWakesMu.Unlock()
			return
		}
	}
	r.pendingWorkerWakes[watchID] = append(r.pendingWorkerWakes[watchID], item)
	r.pendingWakesMu.Unlock()
}

func (r *deadlineDispatcher) hasPendingWorkerWakes(watchID string) bool {
	if r == nil || watchID == "" {
		return false
	}
	r.pendingWakesMu.Lock()
	defer r.pendingWakesMu.Unlock()
	return len(r.pendingWorkerWakes[watchID]) > 0
}

func (r *deadlineDispatcher) flushPendingWorkerWakes(ctx context.Context, watchID string) error {
	s := r.store
	if !s.Configured() || strings.TrimSpace(watchID) == "" {
		return nil
	}
	r.pendingWakesMu.Lock()
	items := r.pendingWorkerWakes[watchID]
	delete(r.pendingWorkerWakes, watchID)
	r.pendingWakesMu.Unlock()
	if len(items) == 0 {
		return nil
	}
	s.mu.RLock()
	wakeFn := s.onPlainWorkerWake
	s.mu.RUnlock()
	if wakeFn == nil {
		return nil
	}
	var requeue []pendingWorkerWake
	var errs []error
	for _, item := range items {
		var exists int
		err := s.db.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, item.parentSessionID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
		stopped, err := s.IsSessionStopped(ctx, item.parentSessionID)
		if err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
		if stopped {
			continue
		}
		var recordedCount int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM watch_matches m JOIN watch_registrations r ON r.watch_id = m.watch_id WHERE r.session_id = ? AND m.source_occurrence_id = ?`,
			item.parentSessionID, item.occurrenceID).Scan(&recordedCount); err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
		if recordedCount > 0 {
			continue
		}
		if err := wakeFn(ctx, item.parentSessionID, item.jobID, item.status); err != nil {
			requeue = append(requeue, item)
			errs = append(errs, err)
			continue
		}
	}
	if len(requeue) > 0 {
		r.pendingWakesMu.Lock()
		if r.pendingWorkerWakes == nil {
			r.pendingWorkerWakes = make(map[string][]pendingWorkerWake)
		}
		r.pendingWorkerWakes[watchID] = append(requeue, r.pendingWorkerWakes[watchID]...)
		r.pendingWakesMu.Unlock()
	}
	return errors.Join(errs...)
}
