package repochange

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"time"
)

// SentinelDeviceCheckForTest overrides the sentinel same-volume admission check.
var SentinelDeviceCheckForTest atomic.Pointer[func(a, b string) bool]

// SettleRootStatus flushes the root's platform watcher barrier, expedites any
// pending debounced burst, and waits for delivery under one maxWait deadline.
func SettleRootStatus(ctx context.Context, root string, maxWait time.Duration) SettleStatus {
	return processWatchers().SettleStatus(ctx, root, maxWait)
}

// SettleProvesOrder reports whether a quiet settle also proves that every
// earlier local change under the root has been delivered. A platform whose
// stream can deliver the settle marker ahead of older changes does not.
func SettleProvesOrder() bool { return settleMarkerOrdered }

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
	status := SettleQuiet
	if w != nil {
		// Both opening streams must drain before the watcher can flush.
		if w.isStarting() {
			r.debounce.expedite(key)
			r.credDebounce.expedite(key)
		}
		status = w.flushStatus(settleCtx)
		if status == SettleUnsettled {
			return SettleUnsettled
		}
	}
	for _, d := range []*debouncer{r.debounce, r.credDebounce} {
		for _, done := range d.expedite(key) {
			select {
			case <-done:
			case <-settleCtx.Done():
				return SettleUnsettled
			}
		}
	}
	if settleCtx.Err() != nil {
		return SettleUnsettled
	}
	if w == nil {
		return SettleUnwatched
	}
	return status
}

// flushStatus drains events up to "now" from the platform watcher through the
// worktree loop into the debouncer. Even when the platform barrier reports
// SettleUnproven, syncCh and stream-error checks still run within ctx so
// blocked loops, shutdown, and cancellation fail closed.
func (w *worktreeWatcher) flushStatus(ctx context.Context) SettleStatus {
	if w == nil {
		return SettleQuiet
	}
	w.mu.Lock()
	errorsBefore := w.streamErrors
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return SettleUnsettled
	}
	flushResult := SettleQuiet
	if flusher, ok := w.watcher.(flushingPlatformWatcher); ok {
		flushResult = flusher.Flush(ctx)
		if flushResult == SettleUnsettled {
			return SettleUnsettled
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
		closed := w.closed
		interrupted := w.faulted || w.streamErrors != errorsBefore
		w.mu.Unlock()
		if closed {
			return SettleUnsettled
		}
		if interrupted {
			return SettleUnproven
		}
		return flushResult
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
			w.bumpLossEpoch()
			w.debounce.NotifyWorktreeChangesWithCause(ctx, w.root, []WorktreeChange{{Path: ".", Kind: WorktreeChangeResync}}, SourceWatcher, CauseWatcherResync)
			w.refs.reconcile(ctx, w.addRefDir)
		default:
			return status
		}
	}
}
