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

// SettleRootStatus flushes the root's platform watcher barrier, expedites any
// pending debounced burst, and waits for delivery under one maxWait deadline.
func SettleRootStatus(ctx context.Context, root string, maxWait time.Duration) SettleStatus {
	return processWatchers().SettleStatus(ctx, root, maxWait)
}

// SettleStatus flushes any live watcher for root into the debouncer, expedites
// pending bursts, and waits for every pending or running delivery for root to
// finish under one maxWait deadline.
func (r *watcherRegistry) SettleStatus(ctx context.Context, root string, maxWait time.Duration) SettleStatus {
	if maxWait <= 0 {
		return SettleUnsettled
	}
	settleCtx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	if settleCtx.Err() != nil {
		return SettleUnsettled
	}
	if r == nil {
		return SettleUnwatched
	}
	key, err := filepath.Abs(root)
	if err != nil || key == "" {
		return SettleUnsettled
	}
	r.mu.Lock()
	w := r.byDir[key]
	r.mu.Unlock()
	if w != nil {
		// Expedite a freshly bound watcher's opening resync before flushing so
		// its event loop starts immediately instead of waiting on DefaultDebounce.
		if w.isStarting() {
			r.debounce.expedite(key)
		}
		switch status := w.flushStatus(settleCtx); status {
		case SettleQuiet:
		case SettleBarrierTimedOut:
			if ctx.Err() != nil {
				return SettleUnsettled
			}
			if pending := r.debounce.expedite(key); len(pending) > 0 {
				drainCtx, drainCancel := context.WithTimeout(ctx, DefaultDebounce)
				defer drainCancel()
				for _, done := range pending {
					select {
					case <-done:
					case <-drainCtx.Done():
						return SettleUnsettled
					}
				}
			}
			return SettleBarrierTimedOut
		default:
			return status
		}
	}
	for _, done := range r.debounce.expedite(key) {
		select {
		case <-done:
		case <-settleCtx.Done():
			return SettleUnsettled
		}
	}
	if w == nil {
		return SettleUnwatched
	}
	return SettleQuiet
}

// flushStatus drains events up to "now" from the platform watcher through the
// worktree loop into the debouncer.
func (w *worktreeWatcher) flushStatus(ctx context.Context) SettleStatus {
	if w == nil {
		return SettleQuiet
	}
	w.mu.Lock()
	errorsBefore := w.streamErrors
	w.mu.Unlock()
	if flusher, ok := w.watcher.(flushingPlatformWatcher); ok {
		if status := flusher.Flush(ctx); status != SettleQuiet {
			return status
		}
	}
	ack := make(chan SettleStatus, 1)
	select {
	case w.syncCh <- ack:
	case <-w.done:
		return SettleUnsettled
	case <-ctx.Done():
		return SettleUnsettled
	}
	select {
	case status := <-ack:
		if status != SettleQuiet {
			return status
		}
		w.mu.Lock()
		interrupted := w.faulted || w.streamErrors != errorsBefore
		w.mu.Unlock()
		if interrupted {
			return SettleUnproven
		}
		return SettleQuiet
	case <-w.done:
		return SettleUnsettled
	case <-ctx.Done():
		return SettleUnsettled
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
