package sourcecatalog

import (
	"context"
	"slices"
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

// openRootWatch runs under the tree lifecycle read lock. A host releases a
// detached root's stores before closing its watch, so a watch opened here
// while the root was still attached closes with it, and one asked for after
// the detach is refused.
func (c *TreeStores) openRootWatch(ctx context.Context, root string) {
	if c.watch == nil {
		return
	}
	c.attachmentsMu.Lock()
	registrations := slices.Clone(c.attachments)
	c.attachmentsMu.Unlock()
	if len(registrations) > 0 && !slices.ContainsFunc(registrations, func(r *attachmentRegistration) bool {
		attached, err := r.attached(ctx, root)
		return err == nil && attached
	}) {
		return
	}
	c.watch(ctx, root)
}
