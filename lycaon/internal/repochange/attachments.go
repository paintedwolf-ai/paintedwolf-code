package repochange

import (
	"context"
	"errors"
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

// attachedByAny fails when no authority reports root attached and one of them
// could not tell.
func attachedByAny(ctx context.Context, registrations []*attachmentRegistration, root string) (bool, error) {
	if len(registrations) == 0 {
		return true, nil
	}
	var unknown error
	for _, r := range registrations {
		attached, err := r.attached(ctx, root)
		if err == nil && attached {
			return true, nil
		}
		unknown = errors.Join(unknown, err)
	}
	return false, unknown
}

// SetAttachments registers a host's attachment authority and returns its
// release. While any authority is registered, a root a detach released is
// watched again only when one of them reports it attached.
func SetAttachments(attached Attachments) func() {
	return watcherLifetimes.attachments.set(attached)
}

// RootAttached reports whether a project attaches root. A process with no
// registered authority treats every root as attached. An error means that the
// attachment is unknown.
func RootAttached(ctx context.Context, root string) (bool, error) {
	return attachedByAny(ctx, watcherLifetimes.attachments.snapshot(), canonicalDir(root))
}

// EnsureAttachedRoot starts watching a root only while a project attaches it.
// An error means that the attachment is unknown: the root is not watched, and
// the caller must ask again.
func EnsureAttachedRoot(ctx context.Context, root string) error {
	return processWatchers().ensure(ctx, root, true)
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
	key := canonicalDir(root)
	if key == "" {
		return
	}
	r.mu.Lock()
	r.attachments.markReleased(key)
	r.retireFencesLocked(key)
	w := r.byDir[key]
	delete(r.byDir, key)
	r.mu.Unlock()
	if w != nil {
		w.close()
	}
}
