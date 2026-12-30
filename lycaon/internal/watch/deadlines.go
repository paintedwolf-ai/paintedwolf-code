package watch

import (
	"context"
	"errors"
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
		if err := s.deadlines.advanceDeadline(ctx, entry.Key, now); err != nil {
			var dispatch *dispatchDeferred
			if errors.As(err, &dispatch) && entry.Key.Kind != KindEventRetry {
				failures = append(failures, dispatch)
			} else {
				failures = append(failures, s.deadlines.retryDeadline(ctx, entry, err))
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

func (r *deadlineDispatcher) advanceDeadline(ctx context.Context, key DeadlineKey, now time.Time) error {
	s := r.store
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
		return r.runEventRetry(ctx, key.ID)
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

// Once the occurrence is durable, retry dispatch by project, never by
// re-evaluating the trigger or consuming its next deadline.
type dispatchDeferred struct{ error }

func (err *dispatchDeferred) Unwrap() error { return err.error }

func dispatchStandingOrRetry(ctx context.Context, e *StandingEngine, projectID string) error {
	if err := e.DispatchProjectRuns(ctx, projectID); err != nil {
		entry := DeadlineEntry{Key: DeadlineKey{KindStandingRetry, projectID}}
		return &dispatchDeferred{e.store.deadlines.retryDeadline(ctx, entry, err)}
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
	s.deadlines.scheduleEventRetry(ctx, key, err, fn)
}
