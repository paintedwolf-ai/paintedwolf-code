package pythondocuments

import (
	"context"
	"io/fs"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

// RootAdapter is a lightweight view over a shared OverlayAdapter bound to one
// mounted root (RootID + Branch). Multiple RootAdapters mounted at different
// host-spelled guest paths share one overlay, revision pin table, evidence
// sequence, and settlement transaction.
type RootAdapter struct {
	overlay *OverlayAdapter
	root    RootSpec
}

var (
	_ pythonruntime.WorkspaceAdapter   = (*RootAdapter)(nil)
	_ pythonruntime.TimestampAdapter   = (*RootAdapter)(nil)
	_ pythonruntime.TimestampAdapter   = (*OverlayAdapter)(nil)
	_ pythonruntime.TimestampGuestFile = (*overlayFile)(nil)
)

// ForRoot returns a root-bound WorkspaceAdapter sharing this OverlayAdapter.
func (a *OverlayAdapter) ForRoot(rootID, branch string) *RootAdapter {
	return &RootAdapter{overlay: a, root: a.mounts.root(rootID, branch)}
}

func (r *RootAdapter) qualifyGuestPath(rel string) string {
	base := r.root.GuestPath
	if base == "" {
		return rel
	}
	if rel == "" || rel == "." {
		return base
	}
	if strings.HasPrefix(rel, "/") {
		return rel
	}
	if base == "/" {
		return "/" + strings.TrimPrefix(rel, "/")
	}
	return base + "/" + strings.TrimPrefix(rel, "/")
}

func (r *RootAdapter) Open(ctx context.Context, req pythonruntime.OpenRequest) (pythonruntime.GuestFile, pythonruntime.Errno) {
	req.Path = r.qualifyGuestPath(req.Path)
	return r.overlay.Open(ctx, req)
}

func (r *RootAdapter) Stat(ctx context.Context, p string) (pythonruntime.StatInfo, pythonruntime.Errno) {
	return r.overlay.Stat(ctx, r.qualifyGuestPath(p))
}

func (r *RootAdapter) Lstat(ctx context.Context, p string) (pythonruntime.StatInfo, pythonruntime.Errno) {
	return r.overlay.Lstat(ctx, r.qualifyGuestPath(p))
}

func (r *RootAdapter) ReadDir(ctx context.Context, p string) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	return r.overlay.ReadDir(ctx, r.qualifyGuestPath(p))
}

func (r *RootAdapter) Mkdir(ctx context.Context, p string, perm fs.FileMode) pythonruntime.Errno {
	return r.overlay.Mkdir(ctx, r.qualifyGuestPath(p), perm)
}

func (r *RootAdapter) Unlink(ctx context.Context, p string) pythonruntime.Errno {
	return r.overlay.Unlink(ctx, r.qualifyGuestPath(p))
}

func (r *RootAdapter) Rmdir(ctx context.Context, p string) pythonruntime.Errno {
	return r.overlay.Rmdir(ctx, r.qualifyGuestPath(p))
}

func (r *RootAdapter) Rename(ctx context.Context, oldPath, newPath string) pythonruntime.Errno {
	return r.overlay.Rename(ctx, r.qualifyGuestPath(oldPath), r.qualifyGuestPath(newPath))
}

func (r *RootAdapter) Readlink(ctx context.Context, p string) (string, pythonruntime.Errno) {
	return r.overlay.Readlink(ctx, r.qualifyGuestPath(p))
}

func (r *RootAdapter) Utimens(ctx context.Context, p string, atim, mtim int64, followSymlinks bool) pythonruntime.Errno {
	return r.overlay.Utimens(ctx, r.qualifyGuestPath(p), atim, mtim, followSymlinks)
}

func (r *RootAdapter) Settle(ctx context.Context, cleanCompletion bool) (*pythonruntime.SettlementReport, error) {
	return r.overlay.Settle(ctx, cleanCompletion)
}

// Utimens stages explicit access and modification times on the target in the
// overlay. Clean settlement publishes surviving explicit times through the
// reviewed metadata door (set_times).
func (a *OverlayAdapter) Utimens(ctx context.Context, rawPath string, atim, mtim int64, followSymlinks bool) pythonruntime.Errno {
	target, _, errno := a.mounts.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	if target.Namespace != pythonruntime.NamespaceWorkspace {
		return pythonruntime.ErrnoEROFS
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	resolved, symErrno := a.followSymlinksLocked(ctx, target, followSymlinks)
	if symErrno != pythonruntime.ErrnoSuccess {
		return symErrno
	}
	target = resolved
	// Re-check destination root read-only authority after symlink traversal.
	if a.mounts.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}

	k := a.mounts.canonicalKey(target)
	node, inOverlay := a.overlay[k]
	if inOverlay && node.kind == nodeTombstone {
		return pythonruntime.ErrnoENOENT
	}
	if !inOverlay {
		snap, statErr := a.pinHostStateLocked(ctx, target, PinOriginStat)
		if statErr != pythonruntime.ErrnoSuccess {
			return statErr
		}
		if snap.IsSymlink && !followSymlinks {
			return pythonruntime.ErrnoEINVAL
		}
		// Editor-only file with neither a backing entry nor a pending create
		// cannot receive durable file times.
		if snap.Revision.UnsavedDraft && snap.Revision.Absent {
			return pythonruntime.ErrnoEINVAL
		}
		kind := nodeFile
		if snap.IsDir {
			kind = nodeDir
		} else if snap.IsSymlink {
			kind = nodeSymlink
		}
		if ro, hasRO := a.readObjects[k]; hasRO && !ro.unlinked {
			delete(a.readObjects, k)
			node = ro
		} else {
			ino := snap.Inode
			if ino == 0 {
				ino = a.allocInodeLocked()
			}
			node = newNodeFromSnapshot(snap, kind, a.now().UTC(), ino, append([]byte(nil), snap.Bytes...))
		}
		a.overlay[k] = node
	}

	if inOverlay && node.lazyHostTarget != nil {
		if _, statErr := a.pinHostStateLocked(ctx, *node.lazyHostTarget, PinOriginStat); statErr != pythonruntime.ErrnoSuccess {
			return statErr
		}
	}

	if node.kind == nodeSymlink && !followSymlinks {
		return pythonruntime.ErrnoEINVAL
	}
	return a.applyNodeTimesLocked(node, atim, mtim, pythonruntime.ParentOperationID(ctx))
}

func applyOverlayNodeTimestamps(node *overlayNode, atim, mtim int64, allocSeq func() uint64, parentOpID string) (pythonruntime.CanonicalTarget, bool, bool) {
	updated := false
	node.mu.Lock()
	if atim != experimentalsys.UTIME_OMIT {
		node.accessTime = time.Unix(0, atim).UTC()
		node.atimeExplicit = true
		node.metadataModified = true
		updated = true
	}
	if mtim != experimentalsys.UTIME_OMIT {
		node.modTime = time.Unix(0, mtim).UTC()
		node.mtimeExplicit = true
		node.metadataModified = true
		updated = true
	}
	if updated {
		node.metadataSeq = allocSeq()
		if parentOpID != "" {
			node.metadataParentOpID = parentOpID
		}
	}
	target := node.target
	isDir := node.kind == nodeDir
	node.mu.Unlock()
	return target, isDir, updated
}

func (a *OverlayAdapter) applyNodeTimesLocked(node *overlayNode, atim, mtim int64, parentOpID string) pythonruntime.Errno {
	target, isDir, updated := applyOverlayNodeTimestamps(node, atim, mtim, a.allocSeqLocked, parentOpID)
	if isDir && mtim != experimentalsys.UTIME_OMIT && target.Namespace == pythonruntime.NamespaceWorkspace {
		delete(a.dirModTime, a.mounts.canonicalKey(target))
	}
	if updated && target.Namespace == pythonruntime.NamespaceWorkspace {
		a.recordOverlayEventLocked(parentOpID, "set_times", target, nil, 0, nil)
	}
	return pythonruntime.ErrnoSuccess
}

func (f *overlayFile) Utimens(atim, mtim int64) pythonruntime.Errno {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return pythonruntime.ErrnoEBADF
	}
	f.mu.Unlock()

	f.adapter.mu.Lock()
	defer f.adapter.mu.Unlock()

	f.node.mu.Lock()
	target := f.node.target
	unlinked := f.node.unlinked
	f.node.mu.Unlock()

	if unlinked {
		return pythonruntime.ErrnoENOENT
	}
	if r, ok := f.adapter.mounts.rootsByID[target.RootID]; ok && r.ReadOnly {
		return pythonruntime.ErrnoEROFS
	}
	if target.Namespace == pythonruntime.NamespaceWorkspace {
		k := f.adapter.mounts.canonicalKey(target)
		if ro, ok := f.adapter.readObjects[k]; ok && ro == f.node {
			if atim != experimentalsys.UTIME_OMIT || mtim != experimentalsys.UTIME_OMIT {
				f.adapter.overlay[k] = f.node
				delete(f.adapter.readObjects, k)
			}
		} else if ov, ok := f.adapter.overlay[k]; !ok || ov != f.node {
			return pythonruntime.ErrnoENOENT
		}
	}
	return f.adapter.applyNodeTimesLocked(f.node, atim, mtim, f.parentOpID)
}
