package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// AdvanceDue processes one bounded pass. Failures belong to individual keys.
func (s *Store) AdvanceDue(ctx context.Context) error {
	if !s.Configured() {
		return nil
	}
	now := s.clock.Now()
	var failures []error
	var probes []DeadlineEntry
	for _, entry := range s.heap.PopDue(now) {
		if entry.Key.Kind == KindSamplerProbe {
			probes = append(probes, entry)
			continue
		}
		if err := s.advanceDeadline(ctx, entry.Key, now); err != nil {
			var dispatch *dispatchDeferred
			if errors.As(err, &dispatch) && entry.Key.Kind != KindEventRetry {
				failures = append(failures, dispatch)
			} else {
				failures = append(failures, s.retryDeadline(ctx, entry, err))
			}
		}
	}
	if len(probes) > 0 {
		if err := stepSamplerRoundRobin(s, ctx, now, probes); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (s *Store) advanceDeadline(ctx context.Context, key DeadlineKey, now time.Time) error {
	switch key.Kind {
	case KindSamplerProbe:
		return errors.New("sampler probes require round-robin dispatch")
	case KindWatchExpiry:
		return expireWatch(ctx, s, key.ID, now)
	case KindProducerReplay:
		return retryProducerFacts(ctx, s, key.ID)
	case KindSessionReplay:
		return retrySessionProducerFacts(ctx, s, key.ID)
	case KindEventRetry:
		return s.runEventRetry(ctx, key.ID)
	case KindWaitDeadline:
		return settleDueLease(ctx, s, key.ID, now)
	case KindWakeRetry:
		if key.ID != "" {
			s.OfferAmbientWake(key.ID)
		}
		return nil
	case KindWatchTimer:
		if key.ID != "" {
			return fireWatchTimer(ctx, s, key.ID, now)
		}
	case KindStandingTimer, KindStandingGap, KindStandingRetry, KindStandingSession, KindStandingOutcome, KindStandingRetention:
		return handleStandingScheduleEntry(ctx, s.Standing(), key, now)
	}
	return nil
}

func (s *Store) scheduleDeadlineRetry(ctx context.Context, entry DeadlineEntry, err error) {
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

func (s *Store) retryDeadline(ctx context.Context, entry DeadlineEntry, err error) error {
	s.scheduleDeadlineRetry(ctx, entry, err)
	return fmt.Errorf("deadline %d %s: %w", entry.Key.Kind, entry.Key.ID, err)
}

// Once the occurrence is durable, retry dispatch by project, never by
// re-evaluating the trigger or consuming its next deadline.
type dispatchDeferred struct{ error }

func (err *dispatchDeferred) Unwrap() error { return err.error }

func dispatchStandingOrRetry(ctx context.Context, e *StandingEngine, projectID string) error {
	if err := e.DispatchProjectRuns(ctx, projectID); err != nil {
		entry := DeadlineEntry{Key: DeadlineKey{KindStandingRetry, projectID}}
		return &dispatchDeferred{e.store.retryDeadline(ctx, entry, err)}
	}
	return nil
}

// Store returns the backing watch store for this standing engine.
func (e *StandingEngine) Store() *Store {
	if e == nil {
		return nil
	}
	return e.store
}

// ErrNonRetryable marks a permanent watch delivery error (such as missing
// required input) that must be logged once and not retried.
var ErrNonRetryable = errors.New("non-retryable watch error")

func isNonRetryableError(err error) bool {
	if err == nil {
		return false
	}
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		if cur == ErrNonRetryable {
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

// DeliverOrRetry runs a state-rechecking step once; on retryable failure it
// schedules fn on the deadline heap under key and logs the error so callers
// have no error left to drop.
func (s *Store) DeliverOrRetry(ctx context.Context, key string, fn func(context.Context) error) {
	if !s.Configured() || fn == nil {
		return
	}
	err := fn(ctx)
	if err == nil {
		return
	}
	s.scheduleEventRetry(ctx, key, err, fn)
}

func (s *Store) scheduleEventRetry(ctx context.Context, key string, err error, fn func(context.Context) error) {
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
	s.retryEventsMu.Lock()
	if s.retryEvents == nil {
		s.retryEvents = make(map[string]retryEventEntry)
	}
	s.retryEventSeq++
	s.retryEvents[key] = retryEventEntry{
		id:       s.retryEventSeq,
		deadline: s.clock.Now().Add(eventRetryTTL),
		fn:       fn,
	}
	s.retryEventsMu.Unlock()
	s.scheduleDeadlineRetry(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindEventRetry, ID: key}}, err)
}

func (s *Store) runEventRetry(ctx context.Context, key string) error {
	s.retryEventsMu.Lock()
	entry, ok := s.retryEvents[key]
	s.retryEventsMu.Unlock()
	if !ok || entry.fn == nil {
		return nil
	}
	if !entry.deadline.IsZero() && s.clock.Now().After(entry.deadline) {
		slog.WarnContext(ctx, "dropping expired watch retry", "key", key)
		s.clearEventRetry(key, entry.id)
		return nil
	}
	if err := entry.fn(ctx); err != nil {
		if isNonRetryableError(err) {
			slog.WarnContext(ctx, "watch retry stopped on non-retryable error", "key", key, "error", err)
			s.clearEventRetry(key, entry.id)
			return nil
		}
		return err
	}
	s.clearEventRetry(key, entry.id)
	return nil
}

func (s *Store) clearEventRetry(key string, id uint64) {
	if strings.TrimSpace(key) == "" {
		return
	}
	s.retryEventsMu.Lock()
	if current, ok := s.retryEvents[key]; ok && current.id == id {
		delete(s.retryEvents, key)
	}
	s.retryEventsMu.Unlock()
}
