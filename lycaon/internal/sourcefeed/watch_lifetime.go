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
	stopped    atomic.Bool
	batchEpoch atomic.Uint64
	work       workscope.Group
	mu         sync.Mutex
	callbacks  map[watchKey]*registeredObserver
	draining   []*projectWatch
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
	var unused []string
	for _, watch := range removed {
		unused = append(unused, unusedWatchRootsLocked(watch)...)
		watch.unbind()
	}
	for _, root := range unused {
		repochange.CloseRoot(root)
	}
	watchRegMu.Unlock()
	if len(removed) > 0 {
		o.mu.Lock()
		o.draining = append(o.draining, removed...)
		o.mu.Unlock()
	}
	for _, watch := range removed {
		watch.changes.close(context.WithoutCancel(ctx))
	}
}

// Wait drains admitted work before dropping every captured host callback.
func (o *WatchLifetime) Wait(ctx context.Context) error {
	watchRegMu.Lock()
	var pending []*changeConverger
	for _, watch := range watchers {
		if watch.lifetime == o {
			pending = append(pending, watch.changes)
		}
	}
	watchRegMu.Unlock()
	o.mu.Lock()
	drainingWatches := append([]*projectWatch(nil), o.draining...)
	for _, watch := range drainingWatches {
		pending = append(pending, watch.changes)
	}
	o.mu.Unlock()
	for _, changes := range pending {
		if err := changes.wait(ctx); err != nil {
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
	o.mu.Lock()
	draining := o.draining
	o.draining = nil
	for _, callback := range o.callbacks {
		callback.mu.Lock()
		callback.fn = nil
		callback.lifetime = nil
		callback.mu.Unlock()
	}
	o.callbacks = nil
	o.mu.Unlock()
	if len(draining) > 0 {
		watchRegMu.Lock()
		for _, watch := range draining {
			watch.lifetime = nil
			watch.external = nil
		}
		watchRegMu.Unlock()
		for _, watch := range draining {
			watch.changes.release()
		}
	}
	return nil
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
	var pending []*changeConverger
	for _, watch := range watchers {
		if watch.lifetime == o {
			pending = append(pending, watch.changes)
		}
	}
	watchRegMu.Unlock()
	o.mu.Lock()
	for _, watch := range o.draining {
		pending = append(pending, watch.changes)
	}
	o.mu.Unlock()
	for _, changes := range pending {
		if changes.busy() {
			return true
		}
	}
	return false
}
