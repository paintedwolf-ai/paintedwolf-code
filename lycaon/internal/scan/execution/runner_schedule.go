package execution

import (
	"context"
	"log/slog"
	"time"

	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
)

func (r *Runner) retryDelay() time.Duration {
	if r.RetryDelay > 0 {
		return r.RetryDelay
	}
	return time.Duration(scancfg.DefaultRunnerConfig().Runner.RetryDelayMs) * time.Millisecond
}

func (r *Runner) publicationDue(id string) bool {
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	return !r.publishAfter[id].After(time.Now())
}

func (r *Runner) nextWake(ctx context.Context) time.Duration {
	delay := r.ReconcileInterval
	if delay <= 0 {
		delay = scancfg.DefaultRunnerConfig().ReconcileInterval()
	}
	expiry, err := r.runs.NextLeaseExpiry(ctx)
	if err != nil {
		slog.WarnContext(ctx, "read scan lease deadline", "error", err)
		return min(delay, r.retryDelay())
	}
	delay = sooner(delay, expiry)
	if r.Settings != nil && !r.Settings.Effective().Enabled {
		return delay
	}
	if r.Coordinator == nil {
		return delay
	}
	ids, err := r.runs.WarmingObligationIDs(ctx, 8)
	if err != nil {
		slog.WarnContext(ctx, "read warming scan deadlines", "error", err)
		return min(delay, r.retryDelay())
	}
	r.publishMu.Lock()
	defer r.publishMu.Unlock()
	for _, id := range ids {
		at := r.publishAfter[id]
		if at.IsZero() {
			return 0
		}
		delay = sooner(delay, at)
	}
	return delay
}

// waitForWork reports whether the delay elapsed rather than a signal arriving.
func (r *Runner) waitForWork(ctx context.Context, wake, settingsChanged <-chan struct{}, delay time.Duration) bool {
	timer := time.NewTimer(max(delay, 0))
	defer timer.Stop()
	for {
		var probe <-chan chan bool
		if r.activeWorkers.Load() == 0 {
			probe = r.idleProbe
		}
		select {
		case <-ctx.Done():
			return false
		case <-wake:
			return false
		case <-settingsChanged:
			return false
		case <-timer.C:
			return true
		case <-r.workerIdle:
		case ack := <-probe:
			if wakeReady(ctx, wake, settingsChanged) {
				ack <- false
				return false
			}
			ack <- r.activeWorkers.Load() == 0
		}
	}
}

func wakeReady(ctx context.Context, wake, settingsChanged <-chan struct{}) bool {
	select {
	case <-ctx.Done():
		return true
	case <-wake:
		return true
	case <-settingsChanged:
		return true
	default:
		return false
	}
}

func (r *Runner) workerDone() {
	if r.activeWorkers.Add(-1) == 0 && r.workerIdle != nil {
		select {
		case r.workerIdle <- struct{}{}:
		default:
		}
	}
}

func sooner(delay time.Duration, deadline time.Time) time.Duration {
	if deadline.IsZero() {
		return delay
	}
	return min(delay, max(time.Until(deadline), 0))
}
