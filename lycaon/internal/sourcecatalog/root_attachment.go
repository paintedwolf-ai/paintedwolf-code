package sourcecatalog

import (
	"context"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/workcount"
)

// watchNewIndexRoot orders the first walk after its watch opens. A last-root
// release waits for that opening through the same gate as store retirement.
func (c *TreeStores) watchNewIndexRoot(ctx context.Context, projectID string, root Root, key string) error {
	workcount.RLockCounted(ctx, &c.treeLifecycle)
	fenced := c.fenced[rootBinding{projectID, root.Path}] > 0
	c.treeLifecycle.RUnlock()
	if fenced {
		return pagedview.ErrExpired
	}
	workcount.LockCounted(ctx, &c.mu)
	found := c.trees[key] != nil
	c.mu.Unlock()
	if found {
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
	c.openRootWatch(ctx, gate.root)
	return nil
}

func (c *TreeStores) openRootWatch(ctx context.Context, root string) {
	if c.watch == nil {
		return
	}
	c.watch(ctx, root)
}
