package sessions

import (
	"io/fs"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/descriptors"
)

// pinnedRootAnchor holds a live *os.Root directory handle for one attached
// credentialRoot generation so the OS cannot recycle the directory identity
// while the generation or any in-flight unlocked proof or scan relies on it.
//
// Ownership and lock ordering:
//   - Constructed with refs == 1 for the owning credentialRoot generation.
//   - Unlocked readers call acquire() under i.mu and release() outside i.mu.
//   - Owner retirement detaches the anchor under i.mu and calls releaseOwner()
//     outside i.mu.
//   - The underlying *os.Root and descriptor lease close once refs reaches 0,
//     always outside both a.mu and i.mu.
type pinnedRootAnchor struct {
	mu          sync.Mutex
	root        *os.Root
	lease       *descriptors.Lease
	info        fs.FileInfo
	refs        int
	ownerClosed bool
	closed      bool
}

func openPinnedRootAnchor(path string) *pinnedRootAnchor {
	lease, ok := descriptors.Process().TryAcquire(descriptors.Watch, 1)
	if !ok {
		return nil
	}
	preInfo, err := os.Lstat(path)
	if err != nil || !hasValidRootFSIdentity(preInfo) {
		lease.Release()
		return nil
	}
	handle, err := os.OpenRoot(path)
	if err != nil {
		descriptors.Process().NoteError(err)
		lease.Release()
		return nil
	}
	statInfo, err := handle.Stat(".")
	if err != nil || !hasValidRootFSIdentity(statInfo) || !os.SameFile(preInfo, statInfo) {
		_ = handle.Close()
		lease.Release()
		return nil
	}
	postInfo, err := os.Lstat(path)
	if err != nil || !hasValidRootFSIdentity(postInfo) || !os.SameFile(statInfo, postInfo) {
		_ = handle.Close()
		lease.Release()
		return nil
	}
	return &pinnedRootAnchor{
		root:  handle,
		lease: lease,
		info:  statInfo,
		refs:  1,
	}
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
	var handle *os.Root
	var lease *descriptors.Lease
	a.mu.Lock()
	if a.refs > 0 {
		a.refs--
		if a.refs == 0 && !a.closed {
			a.closed = true
			handle, lease = a.root, a.lease
			a.root, a.lease = nil, nil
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
	var handle *os.Root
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
			handle, lease = a.root, a.lease
			a.root, a.lease = nil, nil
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

func (a *pinnedRootAnchor) isClosed() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.closed
}

func (a *pinnedRootAnchor) refCount() int {
	if a == nil {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refs
}

func (a *pinnedRootAnchor) rawRoot() *os.Root {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.root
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
