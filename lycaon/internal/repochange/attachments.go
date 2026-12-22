package repochange

import (
	"context"
	"slices"
	"sync"
)

// Attachments reports whether some project attaches a filesystem root.
type Attachments func(ctx context.Context, root string) (bool, error)

type attachmentRegistration struct{ attached Attachments }

type attachmentRegistry struct {
	mu            sync.Mutex
	registrations []*attachmentRegistration
}

func (a *attachmentRegistry) set(attached Attachments) func() {
	if a == nil || attached == nil {
		return func() {}
	}
	registration := &attachmentRegistration{attached: attached}
	a.mu.Lock()
	a.registrations = append(a.registrations, registration)
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.registrations = slices.DeleteFunc(a.registrations, func(r *attachmentRegistration) bool { return r == registration })
	}
}

func (a *attachmentRegistry) snapshot() []*attachmentRegistration {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.registrations) == 0 {
		return nil
	}
	return slices.Clone(a.registrations)
}

func allowsRootWatch(ctx context.Context, registrations []*attachmentRegistration, root string) bool {
	if len(registrations) == 0 {
		return true
	}
	return slices.ContainsFunc(registrations, func(r *attachmentRegistration) bool {
		attached, err := r.attached(ctx, root)
		return err == nil && attached
	})
}

// SetAttachments registers a host's attachment authority and returns its
// release. While any authority is registered, EnsureRoot opens a watch only
// when one of them reports the root attached.
func SetAttachments(attached Attachments) func() {
	return watcherLifetimes.attachments.set(attached)
}
