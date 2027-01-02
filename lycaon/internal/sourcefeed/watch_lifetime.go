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
	stopped      atomic.Bool
	batchEpoch   atomic.Uint64
	work         workscope.Group
	mu           sync.Mutex
	callbacks    map[watchKey]*registeredObserver
	retiring     map[*changeConverger]struct{}
	stoppedRoots []string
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
	ctx, finish, err := c.lifetime.work.Begin(parent)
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
	if len(unused) > 0 {
		o.mu.Lock()
		o.stoppedRoots = append(o.stoppedRoots, unused...)
		o.mu.Unlock()
	}
	for _, watch := range removed {
		watch.changes.close(context.WithoutCancel(ctx))
	}
}

func (o *WatchLifetime) trackRetiring(c *changeConverger) {
	if o == nil || c == nil || !c.busy() {
		return
	}
	o.mu.Lock()
	for existing := range o.retiring {
		if !existing.busy() {
			delete(o.retiring, existing)
		}
	}
	if o.retiring == nil {
		o.retiring = make(map[*changeConverger]struct{})
	}
	o.retiring[c] = struct{}{}
	o.mu.Unlock()
}

func (o *WatchLifetime) retiringConvergers() []*changeConverger {
	o.mu.Lock()
	defer o.mu.Unlock()
	if len(o.retiring) == 0 {
		return nil
	}
	pending := make([]*changeConverger, 0, len(o.retiring))
	for c := range o.retiring {
		if !c.busy() {
			delete(o.retiring, c)
			continue
		}
		pending = append(pending, c)
	}
	return pending
}

// Wait drains admitted work before dropping every captured host callback.
func (o *WatchLifetime) Wait(ctx context.Context) error {
	for {
		epoch := o.Epoch()
		watchRegMu.Lock()
		var pending []*changeConverger
		for _, watch := range watchers {
			if watch.lifetime == o {
				pending = append(pending, watch.changes)
			}
		}
		watchRegMu.Unlock()
		pending = append(pending, o.retiringConvergers()...)
		for _, changes := range pending {
			if err := changes.wait(ctx); err != nil {
				return err
			}
		}
		if err := o.work.Wait(ctx); err != nil {
			return err
		}
		if o.Epoch() == epoch && !o.Busy() {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if !o.stopped.Load() {
		return nil
	}
	o.mu.Lock()
	stoppedRoots := o.stoppedRoots
	o.stoppedRoots = nil
	for _, callback := range o.callbacks {
		callback.mu.Lock()
		callback.fn = nil
		callback.mu.Unlock()
	}
	o.callbacks = nil
	o.mu.Unlock()
	if len(stoppedRoots) > 0 {
		watchRegMu.Lock()
		inUse := make(map[string]struct{})
		for _, watch := range watchers {
			for _, root := range watch.roots {
				inUse[root.Path] = struct{}{}
			}
		}
		for _, root := range stoppedRoots {
			if _, ok := inUse[root]; !ok {
				repochange.CloseRoot(root)
			}
		}
		watchRegMu.Unlock()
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
	for _, watch := range watchers {
		if watch.lifetime == o && watch.changes.busy() {
			watchRegMu.Unlock()
			return true
		}
	}
	watchRegMu.Unlock()
	return len(o.retiringConvergers()) > 0
}
