package sourcecatalog

import (
	"context"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/workcount"
)

// watchNewIndexRoot orders the first walk after its watch opens. A last-root
// release waits for that opening through the same gate as store retirement.
func (c *TreeStores) watchNewIndexRoot(ctx context.Context, projectID string, root Root, key string) error {
	for {
		workcount.RLockCounted(ctx, &c.treeLifecycle)
		fenced := c.fenced[rootBinding{projectID, root.Path}] > 0
		c.treeLifecycle.RUnlock()
		if fenced {
			return pagedview.ErrExpired
		}
		workcount.LockCounted(ctx, &c.mu)
		existing := c.trees[key]
		retired := false
		var retireGate *treeGate
		if existing != nil {
			core := existing.core()
			core.mu.Lock()
			retired = core.retired
			retireGate = core.retireGate
			core.mu.Unlock()
		}
		c.mu.Unlock()
		if retired {
			if retireGate == nil {
				return pagedview.ErrExpired
			}
			if err := waitGate(ctx, retireGate); err != nil {
				return err
			}
			continue
		}
		if existing != nil {
			return nil
		}
		gate := &treeGate{root: root.watchRoot()}
		if err := c.lockGate(ctx, gate); err != nil {
			return err
		}
		fenced = c.fenced[rootBinding{projectID, root.Path}] > 0
		c.treeLifecycle.Unlock()
		defer c.closeGate(gate)
		if fenced {
			return pagedview.ErrExpired
		}
		return c.watch(ctx, gate.root)
	}
}
