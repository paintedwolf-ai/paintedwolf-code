package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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

// RetryDelay is how long work that failed waits after so many failures before it.
func RetryDelay(failures int) time.Duration {
	return min(time.Second<<min(failures, 6), time.Minute)
}

func (s *Store) retryDeadline(ctx context.Context, entry DeadlineEntry, err error) error {
	s.rescheduleDeadline(ctx, entry, err)
	return fmt.Errorf("deadline %d %s: %w", entry.Key.Kind, entry.Key.ID, err)
}

func (s *Store) rescheduleDeadline(ctx context.Context, entry DeadlineEntry, err error) {
	delay := RetryDelay(int(entry.failures))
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
