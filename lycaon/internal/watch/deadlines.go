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
			if errors.As(err, &dispatch) {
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

// DeliverOrRetry runs fn once; on failure it schedules fn on the deadline heap
// under key and logs the error so callers have no error left to drop. Callers
// must pass an idempotent fn or one carrying a stable occurrence ID.
func (s *Store) DeliverOrRetry(ctx context.Context, key string, fn func(context.Context) error) {
	if !s.Configured() || fn == nil {
		return
	}
	err := fn(ctx)
	if err == nil {
		s.clearEventRetry(key)
		return
	}
	if strings.TrimSpace(key) == "" {
		slog.WarnContext(ctx, "watch event delivery failed without retry key", "error", err)
		return
	}
	s.retryEventsMu.Lock()
	if s.retryEvents == nil {
		s.retryEvents = make(map[string]func(context.Context) error)
	}
	s.retryEvents[key] = fn
	s.retryEventsMu.Unlock()
	s.scheduleDeadlineRetry(ctx, DeadlineEntry{Key: DeadlineKey{Kind: KindEventRetry, ID: key}}, err)
}

func (s *Store) runEventRetry(ctx context.Context, key string) error {
	s.retryEventsMu.Lock()
	fn := s.retryEvents[key]
	s.retryEventsMu.Unlock()
	if fn == nil {
		return nil
	}
	if err := fn(ctx); err != nil {
		return err
	}
	s.clearEventRetry(key)
	return nil
}

func (s *Store) clearEventRetry(key string) {
	if strings.TrimSpace(key) == "" {
		return
	}
	s.retryEventsMu.Lock()
	delete(s.retryEvents, key)
	s.retryEventsMu.Unlock()
}
