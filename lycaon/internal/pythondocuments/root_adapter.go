package pythondocuments

import (
	"context"
	"io/fs"
	"path"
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
	_ pythonruntime.WorkspaceAdapter = (*RootAdapter)(nil)
	_ pythonruntime.TimestampAdapter = (*RootAdapter)(nil)
	_ pythonruntime.TimestampAdapter = (*OverlayAdapter)(nil)
	_ pythonruntime.TimestampGuestFile = (*overlayFile)(nil)
)

// ForRoot returns a root-bound WorkspaceAdapter sharing this OverlayAdapter.
func (a *OverlayAdapter) ForRoot(rootID, branch string) *RootAdapter {
	for _, r := range a.mountList {
		if r.ID == rootID && r.Branch == branch {
			return &RootAdapter{overlay: a, root: r}
		}
	}
	if r, ok := a.rootsByID[rootID]; ok {
		return &RootAdapter{overlay: a, root: r}
	}
	return &RootAdapter{overlay: a, root: a.defaultRoot}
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
	target, rootSpec, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	if rootSpec.ReadOnly {
		return pythonruntime.ErrnoEROFS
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
	if destRoot, ok := a.rootsByID[target.RootID]; ok && destRoot.ReadOnly {
		return pythonruntime.ErrnoEROFS
	}

	k := CanonicalKeyOf(target)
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
		baseAt := snap.AccessTime
		if baseAt.IsZero() {
			baseAt = snap.ModTime
		}
		if baseAt.IsZero() {
			baseAt = a.now().UTC()
		}
		baseMt := snap.ModTime
		if baseMt.IsZero() {
			baseMt = baseAt
		}
		ino := snap.Inode
		if ino == 0 {
			ino = a.allocInodeLocked()
		}
		node = &overlayNode{
			kind:       kind,
			target:     snap.Target,
			data:       append([]byte(nil), snap.Bytes...),
			mode:       snap.Mode,
			accessTime: baseAt,
			modTime:    baseMt,
			dev:        snap.Dev,
			inode:      ino,
			linkTarget: snap.LinkTarget,
		}
		a.overlay[k] = node
	}

	if node.kind == nodeSymlink && !followSymlinks {
		return pythonruntime.ErrnoEINVAL
	}
	return a.applyNodeTimesLocked(node, atim, mtim, pythonruntime.ParentOperationID(ctx))
}

func (a *OverlayAdapter) applyNodeTimesLocked(node *overlayNode, atim, mtim int64, parentOpID string) pythonruntime.Errno {
	now := a.now().UTC()
	node.mu.Lock()
	if atim != experimentalsys.UTIME_OMIT {
		if atim == experimentalsys.UTIME_NOW {
			node.accessTime = now
		} else {
			node.accessTime = time.Unix(0, atim).UTC()
		}
		node.atimeExplicit = true
		node.metadataModified = true
	}
	if mtim != experimentalsys.UTIME_OMIT {
		if mtim == experimentalsys.UTIME_NOW {
			node.modTime = now
		} else {
			node.modTime = time.Unix(0, mtim).UTC()
		}
		node.mtimeExplicit = true
		node.metadataModified = true
	}
	if node.metadataModified {
		node.metadataSeq = a.allocSeqLocked()
		if node.parentOpID == "" && parentOpID != "" {
			node.parentOpID = parentOpID
		}
	}
	target := node.target
	node.mu.Unlock()

	if target.Namespace == pythonruntime.NamespaceWorkspace {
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

	f.node.mu.Lock()
	target := f.node.target
	f.node.mu.Unlock()

	if r, ok := f.adapter.rootsByID[target.RootID]; ok && r.ReadOnly {
		return pythonruntime.ErrnoEROFS
	}
	f.adapter.mu.Lock()
	defer f.adapter.mu.Unlock()
	return f.adapter.applyNodeTimesLocked(f.node, atim, mtim, f.parentOpID)
}

// matchAbsoluteGuestPath resolves an absolute host-spelled guest path against
// the mounted RootSpecs, refusing reserved guest subtrees, blocked ambiguous
// paths, and the untracked shared temp directory.
func (a *OverlayAdapter) matchAbsoluteGuestPath(absPath string) (pythonruntime.CanonicalTarget, RootSpec, bool, pythonruntime.Errno) {
	cleaned := path.Clean(absPath)
	if !strings.HasPrefix(cleaned, "/") {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, false, pythonruntime.ErrnoSuccess
	}
	if pythonruntime.IsReservedGuestPath(cleaned) {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
	}
	for _, blocked := range a.blockedPaths {
		if cleaned == blocked || strings.HasPrefix(cleaned, blocked+"/") {
			return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
		}
	}
	if a.sharedTempPath != "" && (cleaned == a.sharedTempPath || strings.HasPrefix(cleaned, a.sharedTempPath+"/")) {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
	}

	var (
		best    RootSpec
		bestRel string
		bestLen = -1
		found   bool
	)
	for _, r := range a.mountList {
		gp := path.Clean(r.GuestPath)
		if gp == "" || !strings.HasPrefix(gp, "/") {
			continue
		}
		if cleaned == gp {
			if len(gp) > bestLen {
				best = r
				bestRel = ""
				bestLen = len(gp)
				found = true
			}
		} else if gp == "/" {
			if len(gp) > bestLen {
				best = r
				bestRel = strings.TrimPrefix(cleaned, "/")
				bestLen = len(gp)
				found = true
			}
		} else if strings.HasPrefix(cleaned, gp+"/") {
			if len(gp) > bestLen {
				best = r
				bestRel = strings.TrimPrefix(cleaned, gp+"/")
				bestLen = len(gp)
				found = true
			}
		}
	}
	if !found {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, false, pythonruntime.ErrnoSuccess
	}
	return pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    best.ID,
		Branch:    best.Branch,
		RelPath:   bestRel,
	}, best, true, pythonruntime.ErrnoSuccess
}
