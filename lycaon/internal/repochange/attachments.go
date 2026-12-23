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
	// released holds roots a detach gave up, until one is attached again.
	released map[string]struct{}
}

func (a *attachmentRegistry) markReleased(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.released == nil {
		a.released = map[string]struct{}{}
	}
	a.released[key] = struct{}{}
}

func (a *attachmentRegistry) clearReleased(key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.released, key)
}

func (a *attachmentRegistry) isReleased(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, released := a.released[key]
	return released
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

func attachedByAny(ctx context.Context, registrations []*attachmentRegistration, root string) bool {
	if len(registrations) == 0 {
		return true
	}
	return slices.ContainsFunc(registrations, func(r *attachmentRegistration) bool {
		attached, err := r.attached(ctx, root)
		return err == nil && attached
	})
}

// SetAttachments registers a host's attachment authority and returns its
// release. While any authority is registered, a root a detach released is
// watched again only when one of them reports it attached.
func SetAttachments(attached Attachments) func() {
	return watcherLifetimes.attachments.set(attached)
}

// RootAttached reports whether a project attaches root. A process with no
// registered authority treats every root as attached.
func RootAttached(ctx context.Context, root string) bool {
	return attachedByAny(ctx, watcherLifetimes.attachments.snapshot(), rootKey(root))
}

// EnsureAttachedRoot starts watching a root only while a project attaches it.
func EnsureAttachedRoot(ctx context.Context, root string) {
	processWatchers().ensure(ctx, root, true)
}

// ReleaseRoot closes a detached root's watch and refuses late callers that
// still hold the root. Roots never attached, such as linked worktrees, stay
// open to EnsureRoot.
func ReleaseRoot(root string) { processWatchers().ReleaseRoot(root) }

// ReleaseRoot is the instance form of the package-level ReleaseRoot.
func (r *watcherRegistry) ReleaseRoot(root string) {
	if r == nil {
		return
	}
	// A retargeted symlink still holds the directory it was bound to, and late
	// callers resolve the directory it names now.
	r.mu.Lock()
	bound := r.aliases[absClean(root)]
	r.mu.Unlock()
	for _, key := range []string{bound, rootKey(root)} {
		if key != "" {
			r.attachments.markReleased(key)
		}
	}
	r.CloseRoot(root)
}
