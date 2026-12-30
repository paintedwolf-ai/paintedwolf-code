package pythondocuments

import (
	"context"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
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
	target, _, errno := a.resolvePath(rawPath)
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
	if a.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}

	k := a.canonicalKey(target)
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
		snap, statErr := a.pinHostStateLocked(ctx, *node.lazyHostTarget, PinOriginStat)
		if statErr != pythonruntime.ErrnoSuccess {
			return statErr
		}
		if pin, ok := a.pins.Get(*node.lazyHostTarget); ok {
			a.pins.PinEarliest(node.target, pin.BaseRevision, pin.Origin)
		} else {
			a.pins.PinEarliest(node.target, snap.Revision, PinOriginStat)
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
		delete(a.dirModTime, a.canonicalKey(target))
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
	if r, ok := f.adapter.rootsByID[target.RootID]; ok && r.ReadOnly {
		return pythonruntime.ErrnoEROFS
	}
	if target.Namespace == pythonruntime.NamespaceWorkspace {
		k := f.adapter.canonicalKey(target)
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

func (a *OverlayAdapter) rootForTarget(target pythonruntime.CanonicalTarget) (RootSpec, bool) {
	for _, r := range a.mountList {
		if r.ID == target.RootID && r.Branch == target.Branch {
			return r, true
		}
	}
	if r, ok := a.rootsByID[target.RootID]; ok {
		return r, true
	}
	return RootSpec{}, false
}

func (a *OverlayAdapter) isTargetReadOnly(target pythonruntime.CanonicalTarget) bool {
	if target.Namespace == pythonruntime.NamespaceRuntime || target.Namespace == pythonruntime.NamespacePackages {
		return true
	}
	if r, ok := a.rootForTarget(target); ok {
		return r.ReadOnly
	}
	return false
}

func (a *OverlayAdapter) guestPathForTarget(target pythonruntime.CanonicalTarget) (string, bool) {
	r, ok := a.rootForTarget(target)
	if !ok || !strings.HasPrefix(r.GuestPath, "/") {
		return "", false
	}
	base := path.Clean(r.GuestPath)
	rel := cleanRelPath(target.RelPath)
	if rel == "" {
		return base, true
	}
	if base == "/" {
		return "/" + rel, true
	}
	return base + "/" + rel, true
}

func matchAbsPrefixWithFolding(candidate, base string, folding layeredfs.NameFolding) (string, bool) {
	cleanBase := path.Clean(base)
	if cleanBase == "" || !strings.HasPrefix(cleanBase, "/") {
		return "", false
	}
	if candidate == cleanBase {
		return "", true
	}
	if cleanBase == "/" {
		return strings.TrimPrefix(candidate, "/"), true
	}
	if strings.HasPrefix(candidate, cleanBase+"/") {
		return strings.TrimPrefix(candidate, cleanBase+"/"), true
	}
	if !folding.Folds() {
		return "", false
	}
	candParts := strings.Split(strings.TrimPrefix(candidate, "/"), "/")
	baseParts := strings.Split(strings.TrimPrefix(cleanBase, "/"), "/")
	if len(candParts) < len(baseParts) {
		return "", false
	}
	for i, bp := range baseParts {
		if folding.RelKey(candParts[i]) != folding.RelKey(bp) {
			return "", false
		}
	}
	if len(candParts) == len(baseParts) {
		return "", true
	}
	return strings.Join(candParts[len(baseParts):], "/"), true
}

func joinAbsPosix(base, rel string) string {
	cleanBase := path.Clean(base)
	if !strings.HasPrefix(cleanBase, "/") {
		return ""
	}
	cleanRel := cleanRelPath(rel)
	if cleanRel == "" {
		return cleanBase
	}
	if cleanBase == "/" {
		return "/" + cleanRel
	}
	return cleanBase + "/" + cleanRel
}

func checkDeniedAbsPath(blockedPaths []string, sharedTempPath, cleaned string, folding layeredfs.NameFolding) bool {
	if cleaned == "" {
		return false
	}
	if pythonruntime.IsReservedGuestPath(cleaned) {
		return true
	}
	for _, blocked := range blockedPaths {
		if _, ok := matchAbsPrefixWithFolding(cleaned, blocked, folding); ok {
			return true
		}
	}
	if sharedTempPath != "" {
		if _, ok := matchAbsPrefixWithFolding(cleaned, sharedTempPath, folding); ok {
			return true
		}
	}
	return false
}

func absPathDepth(cleaned string) int {
	trimmed := strings.TrimPrefix(path.Clean(cleaned), "/")
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "/") + 1
}

func relPathDepth(rel string) int {
	c := cleanRelPath(rel)
	if c == "" {
		return 0
	}
	return strings.Count(c, "/") + 1
}

func bestMountForSpelling(mountList []RootSpec, cleaned string) (best RootSpec, bestRel string, found bool, conflict bool) {
	bestDepth := -1
	for _, r := range mountList {
		for _, base := range []string{r.GuestPath, r.PhysicalDir} {
			bp := path.Clean(base)
			if bp == "" || !strings.HasPrefix(bp, "/") {
				continue
			}
			rel, ok := matchAbsPrefixWithFolding(cleaned, bp, r.Folding)
			if !ok {
				continue
			}
			depth := absPathDepth(bp)
			if depth > bestDepth {
				best = r
				bestRel = rel
				bestDepth = depth
				found = true
				conflict = false
			} else if depth == bestDepth && found && (r.ID != best.ID || r.Branch != best.Branch || r.ReadOnly != best.ReadOnly) {
				conflict = true
			}
		}
	}
	return best, bestRel, found, conflict
}

// matchAbsoluteGuestPath resolves an absolute host-spelled guest path against
// the mounted RootSpecs, resolving both equivalent logical and physical
// spellings for deny-list, shared-temp, and nested-mount authority checks.
func matchAbsoluteGuestPath(mountList []RootSpec, blockedPaths []string, sharedTempPath, absPath string) (pythonruntime.CanonicalTarget, RootSpec, bool, pythonruntime.Errno) {
	cleaned := path.Clean(absPath)
	if !strings.HasPrefix(cleaned, "/") {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, false, pythonruntime.ErrnoSuccess
	}
	if checkDeniedAbsPath(blockedPaths, sharedTempPath, cleaned, layeredfs.NameFolding{}) {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
	}

	best, bestRel, found, conflict := bestMountForSpelling(mountList, cleaned)
	if conflict {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
	}
	if !found {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, false, pythonruntime.ErrnoSuccess
	}

	seen := make(map[string]struct{}, 4)
	for {
		equiv := []string{cleaned}
		if lp := joinAbsPosix(best.GuestPath, bestRel); lp != "" {
			equiv = append(equiv, lp)
		}
		if pp := joinAbsPosix(best.PhysicalDir, bestRel); pp != "" {
			equiv = append(equiv, pp)
		}
		reselected := false
		bestRelDepth := relPathDepth(bestRel)
		for _, cand := range equiv {
			if checkDeniedAbsPath(blockedPaths, sharedTempPath, cand, best.Folding) {
				return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
			}
			if _, ok := seen[cand]; ok {
				continue
			}
			seen[cand] = struct{}{}
			m2, rel2, found2, conflict2 := bestMountForSpelling(mountList, cand)
			if conflict2 {
				return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
			}
			if found2 && (m2.ID != best.ID || m2.Branch != best.Branch) {
				d2 := relPathDepth(rel2)
				if d2 < bestRelDepth {
					best = m2
					bestRel = rel2
					reselected = true
					break
				}
				if d2 == bestRelDepth {
					return pythonruntime.CanonicalTarget{}, RootSpec{}, true, pythonruntime.ErrnoEACCES
				}
			}
		}
		if !reselected {
			break
		}
	}

	return pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    best.ID,
		Branch:    best.Branch,
		RelPath:   bestRel,
	}, best, true, pythonruntime.ErrnoSuccess
}
