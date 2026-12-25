package sourcefeed

import (
	"context"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/workscope"
	"sync"
	"sync/atomic"
)

// WatchLifetime releases its current routing and drains admitted callbacks.
type WatchLifetime struct {
	stopped       atomic.Bool
	batchEpoch    atomic.Uint64
	work          workscope.Group
	mu            sync.Mutex
	callbacks     map[watchKey]*registeredObserver
	draining      []*projectWatch
	closing       int
	closeIdle     chan struct{}
	afterSnapshot func()
}
type registeredObserver struct {
	mu       sync.Mutex
	fn       ExternalObserver
	lifetime *WatchLifetime
}

func (o *WatchLifetime) observer(key watchKey, fn ExternalObserver) ExternalObserver {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.callbacks == nil {
		o.callbacks = make(map[watchKey]*registeredObserver)
	}
	callback := o.callbacks[key]
	if callback == nil {
		callback = &registeredObserver{lifetime: o}
		o.callbacks[key] = callback
	}
	callback.mu.Lock()
	callback.fn = fn
	callback.mu.Unlock()
	return callback.observe
}
func (c *registeredObserver) observe(parent context.Context, projectID string, batch ExternalBatch) {
	c.mu.Lock()
	lifetime := c.lifetime
	c.mu.Unlock()
	if lifetime == nil {
		return
	}
	ctx, finish, err := lifetime.work.Begin(parent)
	if err != nil {
		return
	}
	defer finish()
	c.mu.Lock()
	fn := c.fn
	c.mu.Unlock()
	if fn != nil && ctx.Err() == nil {
		fn(ctx, projectID, batch)
	}
}

// Stop seals copied callback admission and removes this lifetime's current routing.
func (o *WatchLifetime) Stop(ctx context.Context) {
	o.stopped.Store(true)
	o.work.Stop()
	watchRegMu.Lock()
	var removed []*projectWatch
	for key, watch := range watchers {
		if watch.lifetime == o {
			watch.callbacks.Seal()
			delete(watchers, key)
			removed = append(removed, watch)
		}
	}
	if len(removed) > 0 {
		o.mu.Lock()
		if o.closing == 0 {
			o.closeIdle = make(chan struct{})
		}
		o.closing++
		o.draining = append(o.draining, removed...)
		o.mu.Unlock()
	}
	var unused []string
	for _, watch := range removed {
		unused = append(unused, unusedWatchRootsLocked(watch)...)
		watch.unbind()
	}
	for _, root := range unused {
		repochange.CloseRoot(root)
	}
	watchRegMu.Unlock()
	if len(removed) == 0 {
		return
	}
	defer func() {
		o.mu.Lock()
		o.closing--
		if o.closing == 0 {
			close(o.closeIdle)
		}
		o.mu.Unlock()
	}()
	for _, watch := range removed {
		watch.changes.close(context.WithoutCancel(ctx))
	}
}

// Wait drains admitted work before dropping every captured host callback.
func (o *WatchLifetime) Wait(ctx context.Context) error {
	for {
		watchRegMu.Lock()
		o.mu.Lock()
		closing, closeIdle := o.closing, o.closeIdle
		hook := o.afterSnapshot
		var active []*changeConverger
		for _, watch := range watchers {
			if watch.lifetime == o {
				active = append(active, watch.changes)
			}
		}
		drainingWatches := append([]*projectWatch(nil), o.draining...)
		o.mu.Unlock()
		watchRegMu.Unlock()

		if hook != nil {
			hook()
		}
		if closing > 0 {
			select {
			case <-closeIdle:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		for _, changes := range active {
			if err := changes.wait(ctx); err != nil {
				return err
			}
		}
		for _, watch := range drainingWatches {
			if err := watch.changes.wait(ctx); err != nil {
				return err
			}
		}
		for _, watch := range drainingWatches {
			if err := watch.callbacks.Wait(ctx); err != nil {
				return err
			}
		}
		if err := o.work.Wait(ctx); err != nil {
			return err
		}
		if !o.stopped.Load() {
			return nil
		}
		if o.releaseDrained(drainingWatches) {
			continue
		}
		return nil
	}
}

func (o *WatchLifetime) releaseDrained(drainingWatches []*projectWatch) bool {
	drained := make(map[*projectWatch]struct{}, len(drainingWatches))
	for _, watch := range drainingWatches {
		drained[watch] = struct{}{}
	}
	watchRegMu.Lock()
	o.mu.Lock()
	if o.closing > 0 {
		o.mu.Unlock()
		watchRegMu.Unlock()
		return true
	}
	var remaining, toRelease []*projectWatch
	for _, watch := range o.draining {
		if _, ok := drained[watch]; ok {
			toRelease = append(toRelease, watch)
		} else {
			remaining = append(remaining, watch)
		}
	}
	o.draining = remaining
	hasActive := false
	for _, watch := range watchers {
		if watch.lifetime == o {
			hasActive = true
			break
		}
	}
	if len(o.draining) == 0 && !hasActive {
		for _, callback := range o.callbacks {
			callback.mu.Lock()
			callback.fn = nil
			callback.lifetime = nil
			callback.mu.Unlock()
		}
		o.callbacks = nil
		o.afterSnapshot = nil
	}
	o.mu.Unlock()
	for _, watch := range toRelease {
		watch.lifetime = nil
		watch.external = nil
	}
	watchRegMu.Unlock()
	for _, watch := range toRelease {
		watch.changes.release()
	}
	return len(remaining) > 0
}

// Epoch increases whenever a watch callback or change batch is admitted.
func (o *WatchLifetime) Epoch() uint64 {
	if o == nil {
		return 0
	}
	return o.work.Epoch() + o.batchEpoch.Load()
}

// Busy reports whether any watch callback or change batch is pending or running.
func (o *WatchLifetime) Busy() bool {
	if o == nil {
		return false
	}
	if o.work.Busy() {
		return true
	}
	watchRegMu.Lock()
	o.mu.Lock()
	if o.closing > 0 {
		o.mu.Unlock()
		watchRegMu.Unlock()
		return true
	}
	var pending []*changeConverger
	for _, watch := range watchers {
		if watch.lifetime == o {
			pending = append(pending, watch.changes)
		}
	}
	for _, watch := range o.draining {
		pending = append(pending, watch.changes)
	}
	o.mu.Unlock()
	watchRegMu.Unlock()
	for _, changes := range pending {
		if changes.busy() {
			return true
		}
	}
	return false
}
