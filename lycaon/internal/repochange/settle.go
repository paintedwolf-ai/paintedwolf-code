package repochange

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"time"
)

// SentinelDeviceCheckForTest overrides the sentinel same-volume admission check.
var SentinelDeviceCheckForTest atomic.Pointer[func(a, b string) bool]

func checkSentinelDevice(a, b string, fallback func(a, b string) bool) bool {
	if fn := SentinelDeviceCheckForTest.Load(); fn != nil {
		return (*fn)(a, b)
	}
	if fallback != nil {
		return fallback(a, b)
	}
	return true
}

// SettleRootOutcome flushes the root's platform watcher barrier, expedites any
// pending debounced burst, and waits for delivery under one maxWait deadline,
// reporting both the ordering status and whether the stream was interrupted.
func SettleRootOutcome(ctx context.Context, root string, maxWait time.Duration) SettleOutcome {
	return processWatchers().SettleOutcome(ctx, root, maxWait)
}

// SettleRootStatus flushes the root's platform watcher barrier, expedites any
// pending debounced burst, and waits for delivery under one maxWait deadline.
func SettleRootStatus(ctx context.Context, root string, maxWait time.Duration) SettleStatus {
	return processWatchers().SettleStatus(ctx, root, maxWait)
}

// SettleStatus flushes any live watcher for root into the debouncer, expedites
// pending bursts, and waits for every pending or running delivery for root to
// finish under one maxWait deadline.
func (r *watcherRegistry) SettleStatus(ctx context.Context, root string, maxWait time.Duration) SettleStatus {
	return r.SettleOutcome(ctx, root, maxWait).Status
}

// SettleOutcome is the health-aware form of SettleStatus.
func (r *watcherRegistry) SettleOutcome(ctx context.Context, root string, maxWait time.Duration) SettleOutcome {
	if maxWait <= 0 {
		return SettleOutcome{Status: SettleUnsettled}
	}
	settleCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	if settleCtx.Err() != nil {
		return SettleOutcome{Status: SettleUnsettled}
	}
	if r == nil {
		return SettleOutcome{Status: SettleUnwatched}
	}
	key, err := filepath.Abs(root)
	if err != nil || key == "" {
		return SettleOutcome{Status: SettleUnsettled}
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	outcome := SettleOutcome{Status: SettleQuiet}
	if w != nil {
		// Expedite a freshly bound watcher's opening resync before flushing so
		// its event loop starts immediately instead of waiting on DefaultDebounce.
		if w.isStarting() {
			r.debounce.expedite(key)
		}
		outcome = w.flushOutcome(settleCtx)
		if outcome.Status == SettleUnsettled {
			return outcome
		}
	}
	for _, done := range r.debounce.expedite(key) {
		select {
		case <-done:
		case <-settleCtx.Done():
			return SettleOutcome{Status: SettleUnsettled}
		}
	}
	if settleCtx.Err() != nil {
		return SettleOutcome{Status: SettleUnsettled}
	}
	if w == nil {
		return SettleOutcome{Status: SettleUnwatched}
	}
	return outcome
}

func (w *worktreeWatcher) flushStatus(ctx context.Context) SettleStatus {
	return w.flushOutcome(ctx).Status
}

// flushOutcome drains events up to "now" from the platform watcher through the
// worktree loop into the debouncer. Even when the platform barrier reports
// SettleUnproven, syncCh and stream-error checks still run within ctx so
// blocked loops, shutdown, and cancellation fail closed, and stream errors or
// faults are distinguished from healthy unordered delivery.
func (w *worktreeWatcher) flushOutcome(ctx context.Context) SettleOutcome {
	if w == nil {
		return SettleOutcome{Status: SettleQuiet}
	}
	w.mu.Lock()
	errorsBefore := w.streamErrors
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return SettleOutcome{Status: SettleUnsettled}
	}
	flushResult := SettleQuiet
	if flusher, ok := w.watcher.(flushingPlatformWatcher); ok {
		flushResult = flusher.Flush(ctx)
		if flushResult == SettleUnsettled {
			return SettleOutcome{Status: SettleUnsettled}
		}
	}
	ack := make(chan SettleStatus, 1)
	select {
	case w.syncCh <- ack:
	case <-w.done:
		return SettleOutcome{Status: SettleUnsettled}
	case <-ctx.Done():
		return SettleOutcome{Status: SettleUnsettled}
	}
	select {
	case status := <-ack:
		if status == SettleUnsettled {
			return SettleOutcome{Status: SettleUnsettled}
		}
		w.mu.Lock()
		closed := w.closed
		interrupted := status != SettleQuiet || w.faulted || w.streamErrors != errorsBefore
		w.mu.Unlock()
		if closed {
			return SettleOutcome{Status: SettleUnsettled}
		}
		if interrupted {
			return SettleOutcome{Status: SettleUnproven, Interrupted: true}
		}
		return SettleOutcome{Status: flushResult}
	case <-w.done:
		return SettleOutcome{Status: SettleUnsettled}
	case <-ctx.Done():
		return SettleOutcome{Status: SettleUnsettled}
	}
}

// drainPending processes any events already buffered on the platform watcher
// channels before acknowledging a flush barrier.
func (w *worktreeWatcher) drainPending(ctx context.Context) SettleStatus {
	status := SettleQuiet
	for {
		select {
		case ev, ok := <-w.watcher.EventChannel():
			if !ok {
				return SettleUnsettled
			}
			w.handleWatcherEvent(ctx, ev)
		case err, ok := <-w.watcher.ErrorChannel():
			if !ok {
				return SettleUnsettled
			}
			w.handleWatcherError(ctx, err)
			status = SettleUnproven
		case _, ok := <-w.watcher.ResyncChannel():
			if !ok {
				return SettleUnsettled
			}
			w.debounce.NotifyWorktreeChanges(ctx, w.root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher)
			w.refs.reconcile(ctx, w.addMeasuredDir)
		default:
			return status
		}
	}
}
