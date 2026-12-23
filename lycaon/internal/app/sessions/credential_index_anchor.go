package sessions

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/observability"
)

// pinnedRootAnchor holds a live directory handle for one attached
// credentialRoot generation so the OS cannot recycle the directory identity
// while the generation or any in-flight unlocked proof or scan relies on it.
//
// Platform lifetime pin vs transient scan handles:
//   - On Unix, the lifetime pin holds *os.Root (open directory fd).
//   - On Windows, Go's os.OpenRoot opens with FILE_SHARE_READ|FILE_SHARE_WRITE
//     (omitting FILE_SHARE_DELETE), which would block renaming an attached root
//     while idle. The Windows lifetime pin therefore opens a live directory
//     handle with FILE_SHARE_READ|FILE_SHARE_WRITE|FILE_SHARE_DELETE and
//     FILE_FLAG_BACKUP_SEMANTICS|FILE_FLAG_OPEN_REPARSE_POINT (rejecting
//     reparse points and deriving identity from the handle). Transient *os.Root
//     handles used for anchored scans are opened and closed per scan step.
//
// Ownership and lock ordering:
//   - Constructed with refs == 1 for the owning credentialRoot generation.
//   - Unlocked readers call acquire() under i.mu and release() outside i.mu.
//   - Owner retirement detaches the anchor under i.mu and calls releaseOwner()
//     outside i.mu.
//   - The underlying handle and descriptor lease close once refs reaches 0,
//     always outside both a.mu and i.mu.
type pinnedRootHandle interface {
	Stat() (fs.FileInfo, error)
	Close() error
}

type pinnedRootAnchor struct {
	mu          sync.Mutex
	handle      pinnedRootHandle
	lease       *descriptors.Lease
	info        fs.FileInfo
	refs        int
	ownerClosed bool
	closed      bool
}

// anchorCapacity admits root anchors against the process descriptor budget
// and reports when refused capacity may be available again.
type anchorCapacity interface {
	TryAcquire(descriptors.Class, int) (*descriptors.Lease, bool)
	Acquire(context.Context, descriptors.Class, int) (*descriptors.Lease, error)
	NoteError(error) descriptors.Limit
}

func openPinnedRootAnchor(capacity anchorCapacity, path string) (*pinnedRootAnchor, error) {
	return pinRootAnchor(capacity, openPinnedRootHandle, path)
}

// pinRootAnchor returns descriptors.ErrCapacity when the budget or the OS
// refuses the handle, and errCredentialRootIdentityChanged when the path is
// missing or does not name one stable directory.
func pinRootAnchor(capacity anchorCapacity, open func(string) (pinnedRootHandle, fs.FileInfo, error), path string) (*pinnedRootAnchor, error) {
	lease, ok := capacity.TryAcquire(descriptors.Watch, 1)
	if !ok {
		return nil, descriptors.ErrCapacity
	}
	preInfo, err := os.Lstat(path)
	if err != nil || !hasValidRootFSIdentity(preInfo) {
		lease.Release()
		return nil, errCredentialRootIdentityChanged
	}
	handle, statInfo, err := open(path)
	if err != nil {
		lease.Release()
		if capacity.NoteError(err) != descriptors.NoLimit {
			return nil, fmt.Errorf("%w: %w", descriptors.ErrCapacity, err)
		}
		return nil, errCredentialRootIdentityChanged
	}
	if !hasValidRootFSIdentity(statInfo) || !os.SameFile(preInfo, statInfo) {
		_ = handle.Close()
		lease.Release()
		return nil, errCredentialRootIdentityChanged
	}
	postInfo, err := os.Lstat(path)
	if err != nil || !hasValidRootFSIdentity(postInfo) || !os.SameFile(statInfo, postInfo) {
		_ = handle.Close()
		lease.Release()
		return nil, errCredentialRootIdentityChanged
	}
	return &pinnedRootAnchor{
		handle: handle,
		lease:  lease,
		info:   statInfo,
		refs:   1,
	}, nil
}

func (a *pinnedRootAnchor) identity() fs.FileInfo {
	if a == nil {
		return nil
	}
	return a.info
}

func (a *pinnedRootAnchor) acquire() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ownerClosed || a.closed || a.refs <= 0 {
		return false
	}
	a.refs++
	return true
}

func (a *pinnedRootAnchor) release() {
	if a == nil {
		return
	}
	var handle pinnedRootHandle
	var lease *descriptors.Lease
	a.mu.Lock()
	if a.refs > 0 {
		a.refs--
		if a.refs == 0 && !a.closed {
			a.closed = true
			handle, lease = a.handle, a.lease
			a.handle, a.lease = nil, nil
		}
	}
	a.mu.Unlock()
	if handle != nil {
		_ = handle.Close()
	}
	if lease != nil {
		lease.Release()
	}
}

func (a *pinnedRootAnchor) releaseOwner() {
	if a == nil {
		return
	}
	var handle pinnedRootHandle
	var lease *descriptors.Lease
	a.mu.Lock()
	if a.ownerClosed {
		a.mu.Unlock()
		return
	}
	a.ownerClosed = true
	if a.refs > 0 {
		a.refs--
		if a.refs == 0 && !a.closed {
			a.closed = true
			handle, lease = a.handle, a.lease
			a.handle, a.lease = nil, nil
		}
	}
	a.mu.Unlock()
	if handle != nil {
		_ = handle.Close()
	}
	if lease != nil {
		lease.Release()
	}
}

func releasePinnedAnchors(anchors []*pinnedRootAnchor) {
	for _, a := range anchors {
		a.release()
	}
}

func releaseOwnerAnchors(anchors []*pinnedRootAnchor) {
	for _, a := range anchors {
		a.releaseOwner()
	}
}

// capacityRetryInterval paces retries while the controller's waiter queue is full.
const capacityRetryInterval = 5 * time.Second

// retryWhenCapacityFreesLocked re-admits projectID once the descriptor budget
// grants a watch slot again. One waiter serves every refused project; it
// outlives the admission that started it, so it keeps ctx's values but not its
// cancellation. It requires i.mu.
func (i *credentialIndex) retryWhenCapacityFreesLocked(ctx context.Context, projectID string) {
	i.capacityRefused[projectID] = struct{}{}
	if i.capacityWaiting {
		return
	}
	ctx, finish, err := i.work.Begin(observability.WithCallIdentity(context.WithoutCancel(ctx), observability.CallIdentity{
		Role:    observability.CallRoleBackground,
		Purpose: "credential_capacity_retry",
	}))
	if err != nil {
		return
	}
	i.capacityWaiting = true
	go func() {
		defer finish()
		for i.awaitReleasedCapacity(ctx) {
			i.mu.Lock()
			refused := i.capacityRefused
			i.capacityRefused = map[string]struct{}{}
			i.mu.Unlock()
			for projectID := range refused {
				if _, err := i.admit(ctx, projectID); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "credential-file index re-admission failed", "project_id", projectID)
				}
			}
			i.mu.Lock()
			if len(i.capacityRefused) == 0 {
				i.capacityWaiting = false
				i.mu.Unlock()
				return
			}
			i.mu.Unlock()
		}
		i.mu.Lock()
		i.capacityWaiting = false
		i.mu.Unlock()
	}()
}

// awaitReleasedCapacity blocks until one watch slot could be granted, and
// reports false once ctx ends.
func (i *credentialIndex) awaitReleasedCapacity(ctx context.Context) bool {
	for {
		lease, err := i.capacity.Acquire(ctx, descriptors.Watch, 1)
		if err == nil {
			lease.Release()
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		select {
		case <-i.after(capacityRetryInterval):
		case <-ctx.Done():
			return false
		}
	}
}
