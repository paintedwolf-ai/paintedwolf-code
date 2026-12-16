package sessions

import (
	"io/fs"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/descriptors"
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
	handle, statInfo, err := openPinnedRootHandle(path)
	if err != nil {
		descriptors.Process().NoteError(err)
		lease.Release()
		return nil
	}
	if !hasValidRootFSIdentity(statInfo) || !os.SameFile(preInfo, statInfo) {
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
		handle: handle,
		lease:  lease,
		info:   statInfo,
		refs:   1,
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
