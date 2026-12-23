package sourcecatalog

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Attachments reports whether some project attaches a filesystem root.
type Attachments func(ctx context.Context, root string) (bool, error)

type attachmentRegistration struct{ attached Attachments }

// SetAttachments registers a host's attachment authority and returns its
// release. While any authority is registered, the catalog opens a root's watch
// only when one of them reports the root attached.
func (c *TreeStores) SetAttachments(attached Attachments) func() {
	if c == nil || attached == nil {
		return func() {}
	}
	registration := &attachmentRegistration{attached: attached}
	c.attachmentsMu.Lock()
	c.attachments = append(c.attachments, registration)
	c.attachmentsMu.Unlock()
	return func() {
		c.attachmentsMu.Lock()
		defer c.attachmentsMu.Unlock()
		c.attachments = slices.DeleteFunc(c.attachments, func(r *attachmentRegistration) bool { return r == registration })
	}
}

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

func (c *TreeStores) isRootAttached(ctx context.Context, root string) bool {
	c.attachmentsMu.Lock()
	registrations := slices.Clone(c.attachments)
	c.attachmentsMu.Unlock()
	if len(registrations) == 0 {
		return true
	}
	return slices.ContainsFunc(registrations, func(r *attachmentRegistration) bool {
		attached, err := r.attached(ctx, root)
		return err == nil && attached
	})
}

func (c *TreeStores) openRootWatch(ctx context.Context, root string) {
	if c.watch == nil {
		return
	}
	if !c.isRootAttached(ctx, root) {
		return
	}
	c.watch(ctx, root)
}
