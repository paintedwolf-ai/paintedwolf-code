package pythondocuments

import (
	"context"
	"io/fs"
	"path"
	"slices"
	"sort"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (a *OverlayAdapter) Open(ctx context.Context, req pythonruntime.OpenRequest) (pythonruntime.GuestFile, pythonruntime.Errno) {
	target, _, errno := a.resolvePath(req.Path)
	if errno != pythonruntime.ErrnoSuccess {
		return nil, errno
	}
	if target.Namespace == pythonruntime.NamespaceNullDevice {
		return &nullGuestFile{target: target, now: a.now}, pythonruntime.ErrnoSuccess
	}
	isWrite := req.Flags&(pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate|pythonruntime.OpenAppend) != 0
	if target.Namespace == pythonruntime.NamespaceRuntime || target.Namespace == pythonruntime.NamespacePackages {
		if isWrite {
			return nil, pythonruntime.ErrnoEROFS
		}
		data, ok := a.roFiles[CanonicalKeyOf(target)]
		if !ok {
			return nil, pythonruntime.ErrnoENOENT
		}
		node := &overlayNode{
			kind:    nodeFile,
			target:  target,
			data:    append([]byte(nil), data...),
			mode:    0o444,
			modTime: a.now().UTC(),
		}
		return &overlayFile{adapter: a, node: node, flags: req.Flags, parentOpID: pythonruntime.ParentOperationID(ctx), writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	followFinal := req.Flags&pythonruntime.OpenNoFollow == 0
	resolved, symErrno := a.followSymlinksLocked(ctx, target, followFinal)
	if symErrno != pythonruntime.ErrnoSuccess {
		return nil, symErrno
	}
	target = resolved
	if isWrite && a.isTargetReadOnly(target) {
		return nil, pythonruntime.ErrnoEROFS
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)

	if target.Namespace == pythonruntime.NamespaceScratch {
		return a.openScratchLocked(ctx, parentOpID, target, req)
	}
	return a.openWorkspaceLocked(ctx, parentOpID, target, req, isWrite)
}

func (a *OverlayAdapter) openScratchLocked(ctx context.Context, parentOpID string, target pythonruntime.CanonicalTarget, req pythonruntime.OpenRequest) (pythonruntime.GuestFile, pythonruntime.Errno) {
	k := a.canonicalKey(target)
	n, exists := a.scratch[k]
	if exists && n.kind == nodeTombstone {
		exists = false
		n = nil
	}
	isWrite := req.Flags&(pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate|pythonruntime.OpenAppend) != 0
	if exists {
		if req.Flags&(pythonruntime.OpenCreate|pythonruntime.OpenExclusive) == (pythonruntime.OpenCreate | pythonruntime.OpenExclusive) {
			return nil, pythonruntime.ErrnoEEXIST
		}
		if n.kind == nodeDir {
			if isWrite {
				return nil, pythonruntime.ErrnoEISDIR
			}
			return &overlayFile{adapter: a, node: n, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
		}
		if req.Flags&pythonruntime.OpenDirectory != 0 {
			return nil, pythonruntime.ErrnoENOTDIR
		}
		if req.Flags&pythonruntime.OpenTruncate != 0 {
			n.mu.Lock()
			n.data = nil
			n.modTime = a.now().UTC()
			n.mu.Unlock()
		}
		return &overlayFile{adapter: a, node: n, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
	}
	if req.Flags&pythonruntime.OpenCreate == 0 {
		return nil, pythonruntime.ErrnoENOENT
	}
	if errParent := a.ensureParentDirLocked(ctx, target); errParent != pythonruntime.ErrnoSuccess {
		return nil, errParent
	}
	mode := req.Mode
	if mode == 0 {
		mode = 0o644
	}
	n = &overlayNode{
		kind:             nodeFile,
		target:           target,
		mode:             mode,
		modTime:          a.now().UTC(),
		inode:            a.allocInodeLocked(),
		createdInOverlay: true,
		parentOpID:       parentOpID,
		writeOriginFrame: req.OriginFrame,
		openHandles:      1,
	}
	a.scratch[k] = n
	return &overlayFile{adapter: a, node: n, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) openWorkspaceLocked(ctx context.Context, parentOpID string, target pythonruntime.CanonicalTarget, req pythonruntime.OpenRequest, isWrite bool) (pythonruntime.GuestFile, pythonruntime.Errno) {
	k := a.canonicalKey(target)
	if ov, inOverlay := a.overlay[k]; inOverlay && ov.kind != nodeTombstone {
		if req.Flags&pythonruntime.OpenTruncate != 0 {
			if errno := a.dropTextLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
				return nil, errno
			}
		}
		return a.openExistingOverlayNodeLocked(ctx, parentOpID, ov, req, isWrite)
	}

	hostExists := false
	var snap DocumentSnapshot
	if _, isTombstone := a.overlay[k]; !isTombstone {
		origin := PinOriginRead
		truncate := req.Flags&pythonruntime.OpenTruncate != 0
		if truncate || isWrite && !req.Flags.ReadsExistingContent() {
			origin = PinOriginBlindWrite
		}
		if !truncate {
			a.pins.forgetAbsence(target)
		}
		var snapErrno pythonruntime.Errno
		snap, snapErrno = a.pinHostStateLocked(ctx, target, origin)
		if snapErrno == pythonruntime.ErrnoSuccess {
			hostExists = true
		} else if snapErrno != pythonruntime.ErrnoENOENT {
			return nil, snapErrno
		}
		if truncate {
			if errno := a.dropTextLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
				_ = snap.Text.Close()
				return nil, errno
			}
		}
	}

	if hostExists {
		return openHostSnapshotLocked(ctx, a, parentOpID, k, snap, req, isWrite)
	}
	return a.createOverlayFileLocked(ctx, parentOpID, k, target, req)
}

func (a *OverlayAdapter) openExistingOverlayNodeLocked(ctx context.Context, parentOpID string, ov *overlayNode, req pythonruntime.OpenRequest, isWrite bool) (pythonruntime.GuestFile, pythonruntime.Errno) {
	if req.Flags&(pythonruntime.OpenCreate|pythonruntime.OpenExclusive) == (pythonruntime.OpenCreate | pythonruntime.OpenExclusive) {
		return nil, pythonruntime.ErrnoEEXIST
	}
	if ov.kind == nodeDir {
		if isWrite {
			return nil, pythonruntime.ErrnoEISDIR
		}
		ov.openHandles++
		return &overlayFile{adapter: a, node: ov, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
	}
	if req.Flags&pythonruntime.OpenDirectory != 0 {
		return nil, pythonruntime.ErrnoENOTDIR
	}
	if req.Flags.ReadsExistingContent() && ov.hostPath != "" && ov.keptHostContent {
		if errno := a.reviewHostContentLocked(ctx, req.Path, ov.hostPath); errno != pythonruntime.ErrnoSuccess {
			return nil, errno
		}
	}
	if req.Flags&pythonruntime.OpenTruncate != 0 {
		ov.mu.Lock()
		oldText, _ := ov.resizeLocked(0, nil)
		ov.contentModified = true
		ov.keptHostContent = false
		ov.origin = evidence.CurrentContentOrigins(ctx).Clone()
		ov.originTracked = true
		ov.modTime = a.now().UTC()
		if ov.writeOriginFrame == nil {
			ov.writeOriginFrame = req.OriginFrame
		}
		if ov.parentOpID == "" {
			ov.parentOpID = parentOpID
		}
		ov.mu.Unlock()
		a.releaseTextLocked(oldText)
		ov.mutationSeq = a.allocSeqLocked()
		a.recordOverlayEventLocked(parentOpID, "truncate", ov.target, nil, 0, req.OriginFrame)
	}
	if ov.openHandles == 0 && ov.text != nil {
		if err := ov.text.Retain(); err != nil {
			return nil, mapOSErrno(err)
		}
		a.keepTextLocked(ov.text)
	}
	ov.openHandles++
	return &overlayFile{adapter: a, node: ov, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, currentOrigins: func() evidence.ExternalContent { return evidence.CurrentContentOrigins(ctx) }}, pythonruntime.ErrnoSuccess
}

// reviewHostContentLocked asks a person's rules about the file at hostPath, which
// the program opened as named, before the program gets its content.
func (a *OverlayAdapter) reviewHostContentLocked(ctx context.Context, named, hostPath string) pythonruntime.Errno {
	if a.readRules != nil && hostPath != "" {
		if target, root, errno := a.resolvePath(named); errno == pythonruntime.ErrnoSuccess {
			named = root.hostPath(target.RelPath)
		}
		if err := a.readRules.ReviewRead(ctx, named, hostPath); err != nil {
			return mapOSErrno(err)
		}
	}
	evidence.ReportContentRead(ctx, hostPath)
	return pythonruntime.ErrnoSuccess
}

func snapshotAccessTime(snap DocumentSnapshot, fallback time.Time) time.Time {
	if !snap.AccessTime.IsZero() {
		return snap.AccessTime
	}
	if !snap.ModTime.IsZero() {
		return snap.ModTime
	}
	return fallback
}

func newNodeFromSnapshot(snap DocumentSnapshot, kind nodeKind, fallbackTime time.Time, inode uint64, text *Text) *overlayNode {
	baseAt := snapshotAccessTime(snap, fallbackTime)
	baseMt := snap.ModTime
	if baseMt.IsZero() {
		baseMt = baseAt
	}
	if inode == 0 {
		inode = snap.Inode
	}
	return &overlayNode{
		kind:            kind,
		target:          snap.Target,
		revision:        snap.Revision,
		text:            text,
		mode:            snap.Mode,
		accessTime:      baseAt,
		modTime:         baseMt,
		dev:             snap.Dev,
		inode:           inode,
		linkTarget:      snap.LinkTarget,
		hostPath:        snap.HostPath,
		keptHostContent: kind == nodeFile,
	}
}

func (a *OverlayAdapter) markKeyUnlinkedLocked(k CanonicalKey) {
	if ro, ok := a.readObjects[k]; ok {
		ro.mu.Lock()
		ro.unlinked = true
		oldText := ro.text
		ro.text = nil
		ro.mu.Unlock()
		delete(a.readObjects, k)
		a.releaseTextLocked(oldText)
	}
	if existing, ok := a.overlay[k]; ok && existing.kind != nodeTombstone {
		existing.mu.Lock()
		existing.unlinked = true
		if existing.openHandles <= 0 {
			existing.text = nil
		}
		existing.mu.Unlock()
	}
}

func openHostSnapshotLocked(ctx context.Context, a *OverlayAdapter, parentOpID string, k CanonicalKey, snap DocumentSnapshot, req pythonruntime.OpenRequest, isWrite bool) (pythonruntime.GuestFile, pythonruntime.Errno) {
	if req.Flags&(pythonruntime.OpenCreate|pythonruntime.OpenExclusive) == (pythonruntime.OpenCreate | pythonruntime.OpenExclusive) {
		_ = snap.Text.Close()
		return nil, pythonruntime.ErrnoEEXIST
	}
	if snap.IsDir {
		if isWrite {
			return nil, pythonruntime.ErrnoEISDIR
		}
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			if existing, ok := a.readObjects[k]; ok && !existing.unlinked && existing.revision.Matches(snap.Revision) {
				existing.openHandles++
				return &overlayFile{adapter: a, node: existing, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
			}
			if prev, ok := a.readObjects[k]; ok {
				prev.mu.Lock()
				prev.unlinked = true
				prev.mu.Unlock()
			}
		}
		dirNode := newNodeFromSnapshot(snap, nodeDir, a.now().UTC(), snap.Inode, nil)
		hydrateOverlayDirModTime(a.dirModTime, k, dirNode)
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			dirNode.openHandles = 1
			a.readObjects[k] = dirNode
		}
		return &overlayFile{adapter: a, node: dirNode, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
	}
	if req.Flags&pythonruntime.OpenDirectory != 0 {
		_ = snap.Text.Close()
		return nil, pythonruntime.ErrnoENOTDIR
	}
	var readOpID string
	if req.Flags.ReadsExistingContent() {
		if errno := a.reviewHostContentLocked(ctx, req.Path, snap.HostPath); errno != pythonruntime.ErrnoSuccess {
			_ = snap.Text.Close()
			return nil, errno
		}
		readOpID = a.recordDocumentReadWitnessLocked(parentOpID, snap, req.OriginFrame)
	}
	if !isWrite {
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			if existing, ok := a.readObjects[k]; ok && !existing.unlinked && existing.revision.Matches(snap.Revision) {
				if err := existing.text.Retain(); err != nil {
					_ = snap.Text.Close()
					return nil, mapOSErrno(err)
				}
				existing.openHandles++
				_ = snap.Text.Close()
				return &overlayFile{adapter: a, node: existing, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, readText: existing.text}, pythonruntime.ErrnoSuccess
			}
			if prev, ok := a.readObjects[k]; ok {
				prev.mu.Lock()
				prev.unlinked = true
				prev.mu.Unlock()
			}
			if err := snap.Text.Retain(); err != nil {
				_ = snap.Text.Close()
				return nil, mapOSErrno(err)
			}
			roNode := newNodeFromSnapshot(snap, nodeFile, a.now().UTC(), snap.Inode, a.keepTextLocked(snap.Text))
			roNode.openHandles = 1
			a.readObjects[k] = roNode
			return &overlayFile{adapter: a, node: roNode, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, readText: roNode.text}, pythonruntime.ErrnoSuccess
		}
		roNode := newNodeFromSnapshot(snap, nodeFile, a.now().UTC(), snap.Inode, nil)
		return &overlayFile{adapter: a, node: roNode, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, readText: a.keepTextLocked(snap.Text)}, pythonruntime.ErrnoSuccess
	}
	text := a.keepTextLocked(snap.Text)
	var node *overlayNode
	if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
		if existing, ok := a.readObjects[k]; ok && !existing.unlinked {
			delete(a.readObjects, k)
			if existing.revision.Matches(snap.Revision) {
				existing.mu.Lock()
				oldText := existing.text
				existing.data, existing.text = nil, text
				var truncText *Text
				if req.Flags&pythonruntime.OpenTruncate != 0 {
					truncText, _ = existing.resizeLocked(0, nil)
				}
				existing.modTime = a.now().UTC()
				existing.contentModified = existing.contentModified || req.Flags&pythonruntime.OpenTruncate != 0
				existing.mutationSeq = a.allocSeqLocked()
				existing.parentOpID = parentOpID
				existing.writeOriginFrame = req.OriginFrame
				existing.mu.Unlock()
				a.releaseTextLocked(oldText)
				a.releaseTextLocked(truncText)
				existing.openHandles++
				node = existing
			} else {
				existing.mu.Lock()
				existing.unlinked = true
				existing.mu.Unlock()
			}
		}
	}
	if node == nil {
		now := a.now().UTC()
		node = newNodeFromSnapshot(snap, nodeFile, now, snap.Inode, text)
		if req.Flags&pythonruntime.OpenTruncate != 0 {
			truncText, _ := node.resizeLocked(0, nil)
			a.releaseTextLocked(truncText)
		}
		node.modTime = now
		node.contentModified = req.Flags&pythonruntime.OpenTruncate != 0
		node.mutationSeq = a.allocSeqLocked()
		node.parentOpID = parentOpID
		node.writeOriginFrame = req.OriginFrame
		node.openHandles = 1
	}
	node.mu.Lock()
	if req.Flags&pythonruntime.OpenTruncate != 0 {
		node.keptHostContent = false
		node.origin = evidence.CurrentContentOrigins(ctx).Clone()
	} else {
		node.keptHostContent = true
		node.origin = evidence.ExternalContent{}
	}
	node.originTracked = true
	node.mu.Unlock()
	a.overlay[k] = node
	if req.Flags&pythonruntime.OpenTruncate != 0 {
		a.recordOverlayEventLocked(parentOpID, "truncate", node.target, nil, 0, req.OriginFrame)
	} else {
		a.recordOverlayEventLocked(parentOpID, "open", node.target, nil, node.size(), req.OriginFrame)
	}
	return &overlayFile{adapter: a, node: node, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, currentOrigins: func() evidence.ExternalContent { return evidence.CurrentContentOrigins(ctx) }}, pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) createOverlayFileLocked(ctx context.Context, parentOpID string, k CanonicalKey, target pythonruntime.CanonicalTarget, req pythonruntime.OpenRequest) (pythonruntime.GuestFile, pythonruntime.Errno) {
	if req.Flags&pythonruntime.OpenCreate == 0 {
		return nil, pythonruntime.ErrnoENOENT
	}
	if errParent := a.ensureParentDirLocked(ctx, target); errParent != pythonruntime.ErrnoSuccess {
		return nil, errParent
	}
	mode := req.Mode
	if mode == 0 {
		mode = 0o644
	}
	now := a.now().UTC()
	node := &overlayNode{
		kind:             nodeFile,
		target:           target,
		mode:             mode,
		modTime:          now,
		inode:            a.allocInodeLocked(),
		createdInOverlay: true,
		contentModified:  true,
		mutationSeq:      a.allocSeqLocked(),
		parentOpID:       parentOpID,
		writeOriginFrame: req.OriginFrame,
		openHandles:      1,
		origin:           evidence.CurrentContentOrigins(ctx).Clone(),
		originTracked:    true,
	}
	a.overlay[k] = node
	touchOverlayParentDir(ctx, a, target, now)
	a.recordOverlayEventLocked(parentOpID, "open", target, nil, 0, req.OriginFrame)
	return &overlayFile{adapter: a, node: node, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, currentOrigins: func() evidence.ExternalContent { return evidence.CurrentContentOrigins(ctx) }}, pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Stat(ctx context.Context, rawPath string) (pythonruntime.StatInfo, pythonruntime.Errno) {
	return a.statImpl(ctx, rawPath, true)
}

func (a *OverlayAdapter) Lstat(ctx context.Context, rawPath string) (pythonruntime.StatInfo, pythonruntime.Errno) {
	return a.statImpl(ctx, rawPath, false)
}

func (a *OverlayAdapter) statImpl(ctx context.Context, rawPath string, follow bool) (pythonruntime.StatInfo, pythonruntime.Errno) {
	target, _, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return pythonruntime.StatInfo{}, errno
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolved, symErrno := a.followSymlinksLocked(ctx, target, follow)
	if symErrno != pythonruntime.ErrnoSuccess {
		return pythonruntime.StatInfo{}, symErrno
	}
	info, errno := a.statTargetLocked(ctx, resolved)
	a.lookedLocked(resolved, errno)
	return info, errno
}

func (a *OverlayAdapter) ReadDir(ctx context.Context, rawPath string) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	target, _, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return nil, errno
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolved, symErrno := a.followSymlinksLocked(ctx, target, true)
	if symErrno != pythonruntime.ErrnoSuccess {
		return nil, symErrno
	}
	entries, errno := a.readDirLocked(ctx, resolved)
	if errno != pythonruntime.ErrnoSuccess || a.readRules == nil || resolved.Namespace != pythonruntime.NamespaceWorkspace {
		return entries, errno
	}
	return slices.DeleteFunc(entries, func(entry pythonruntime.DirEntry) bool {
		child := resolved
		child.RelPath = path.Join(cleanRelPath(resolved.RelPath), entry.Name)
		if _, changed := a.overlay[a.canonicalKey(child)]; changed {
			return false
		}
		return a.readRules.Hides(a.rootsByID[resolved.RootID].hostPath(child.RelPath))
	}), errno
}

func (a *OverlayAdapter) readDirLocked(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	info, errno := a.statTargetLocked(ctx, target)
	if errno != pythonruntime.ErrnoSuccess {
		return nil, errno
	}
	if !info.IsDir {
		return nil, pythonruntime.ErrnoENOTDIR
	}
	merged := make(map[string]pythonruntime.DirEntry)
	dirRel := cleanRelPath(target.RelPath)

	if target.Namespace == pythonruntime.NamespaceWorkspace && a.store != nil {
		if hostEntries, hostErrno := a.store.ListDir(ctx, target); hostErrno == pythonruntime.ErrnoSuccess {
			for _, e := range hostEntries {
				merged[e.Name] = e
			}
		}
	}

	var layer map[CanonicalKey]*overlayNode
	switch target.Namespace {
	case pythonruntime.NamespaceScratch:
		layer = a.scratch
	case pythonruntime.NamespaceWorkspace:
		layer = a.overlay
	case pythonruntime.NamespaceRuntime, pythonruntime.NamespacePackages, pythonruntime.NamespaceNullDevice:
	}
	for k, n := range layer {
		if k.Namespace != target.Namespace || k.RootID != target.RootID || k.Branch != target.Branch || k.RelPath == "" || k.RelPath == dirRel {
			continue
		}
		parent := path.Dir(k.RelPath)
		if parent == "." {
			parent = ""
		}
		if parent != dirRel {
			continue
		}
		name := path.Base(k.RelPath)
		if n.kind == nodeTombstone {
			delete(merged, name)
			continue
		}
		merged[name] = pythonruntime.DirEntry{
			Name:      name,
			IsDir:     n.kind == nodeDir,
			IsSymlink: n.kind == nodeSymlink,
			Mode:      n.mode,
		}
	}

	out := make([]pythonruntime.DirEntry, 0, len(merged))
	for _, e := range merged {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Mkdir(ctx context.Context, rawPath string, perm fs.FileMode) pythonruntime.Errno {
	target, _, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolved, symErrno := a.followSymlinksLocked(ctx, target, false)
	if symErrno != pythonruntime.ErrnoSuccess {
		return symErrno
	}
	target = resolved
	if a.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}
	if _, stErrno := a.statTargetLocked(ctx, target); stErrno == pythonruntime.ErrnoSuccess {
		return pythonruntime.ErrnoEEXIST
	}
	if parentErrno := a.ensureParentDirLocked(ctx, target); parentErrno != pythonruntime.ErrnoSuccess {
		return parentErrno
	}
	if perm == 0 {
		perm = 0o755
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)
	node := &overlayNode{
		kind:             nodeDir,
		target:           target,
		mode:             perm | fs.ModeDir,
		modTime:          a.now().UTC(),
		inode:            a.allocInodeLocked(),
		createdInOverlay: true,
		mutationSeq:      a.allocSeqLocked(),
		parentOpID:       parentOpID,
	}
	k := a.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		a.scratch[k] = node
	} else {
		if errno := a.pinHostRevisionLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
			return errno
		}
		delete(a.dirModTime, k)
		a.overlay[k] = node
		touchOverlayParentDir(ctx, a, target, node.modTime)
		a.recordOverlayEventLocked(parentOpID, pythonruntime.WorkspaceMkdir, target, nil, 0, nil)
	}
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Unlink(ctx context.Context, rawPath string) pythonruntime.Errno {
	target, _, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolved, symErrno := a.followSymlinksLocked(ctx, target, false)
	if symErrno != pythonruntime.ErrnoSuccess {
		return symErrno
	}
	target = resolved
	if a.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}
	info, fromHost, stErrno := a.statTargetWithHostLocked(ctx, target)
	if stErrno != pythonruntime.ErrnoSuccess {
		return stErrno
	}
	if info.IsDir {
		return pythonruntime.ErrnoEISDIR
	}
	k := a.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		delete(a.scratch, k)
		return pythonruntime.ErrnoSuccess
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)
	existed := fromHost
	if !existed {
		var exErrno pythonruntime.Errno
		existed, exErrno = a.hostExistenceLocked(ctx, target)
		if exErrno != pythonruntime.ErrnoSuccess {
			return exErrno
		}
	}
	if existed {
		if errno := a.pinHostRevisionLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
			return errno
		}
		if errno := a.dropTextLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
			return errno
		}
	}
	a.markKeyUnlinkedLocked(k)
	if existed {
		a.overlay[k] = &overlayNode{
			kind:        nodeTombstone,
			target:      target,
			mutationSeq: a.allocSeqLocked(),
			parentOpID:  parentOpID,
		}
	} else {
		delete(a.overlay, k)
	}
	touchOverlayParentDir(ctx, a, target, a.now().UTC())
	a.recordOverlayEventLocked(parentOpID, "unlink", target, nil, 0, nil)
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Rmdir(ctx context.Context, rawPath string) pythonruntime.Errno {
	target, _, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolved, symErrno := a.followSymlinksLocked(ctx, target, false)
	if symErrno != pythonruntime.ErrnoSuccess {
		return symErrno
	}
	target = resolved
	if a.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}
	info, fromHost, stErrno := a.statTargetWithHostLocked(ctx, target)
	if stErrno != pythonruntime.ErrnoSuccess {
		return stErrno
	}
	if !info.IsDir {
		return pythonruntime.ErrnoENOTDIR
	}
	entries, rdErrno := a.readDirLocked(ctx, target)
	if rdErrno != pythonruntime.ErrnoSuccess {
		return rdErrno
	}
	if len(entries) > 0 {
		return pythonruntime.ErrnoEEXIST
	}
	k := a.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		delete(a.scratch, k)
		return pythonruntime.ErrnoSuccess
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)
	existed := fromHost
	if !existed {
		var exErrno pythonruntime.Errno
		existed, exErrno = a.hostExistenceLocked(ctx, target)
		if exErrno != pythonruntime.ErrnoSuccess {
			return exErrno
		}
	}
	if existed {
		if errno := a.pinHostRevisionLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
			return errno
		}
	}
	a.markKeyUnlinkedLocked(k)
	if existed {
		a.overlay[k] = &overlayNode{
			kind:        nodeTombstone,
			target:      target,
			mode:        fs.ModeDir,
			mutationSeq: a.allocSeqLocked(),
			parentOpID:  parentOpID,
		}
	} else {
		delete(a.overlay, k)
	}
	delete(a.dirModTime, k)
	touchOverlayParentDir(ctx, a, target, a.now().UTC())
	a.recordOverlayEventLocked(parentOpID, "rmdir", target, nil, 0, nil)
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Rename(ctx context.Context, oldPath, newPath string) pythonruntime.Errno {
	oldTarget, _, errno := a.resolvePath(oldPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	newTarget, _, errno := a.resolvePath(newPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	var symErrno pythonruntime.Errno
	oldTarget, symErrno = a.followSymlinksLocked(ctx, oldTarget, false)
	if symErrno != pythonruntime.ErrnoSuccess {
		return symErrno
	}
	newTarget, symErrno = a.followSymlinksLocked(ctx, newTarget, false)
	if symErrno != pythonruntime.ErrnoSuccess {
		return symErrno
	}
	if oldTarget.Namespace != newTarget.Namespace || oldTarget.RootID != newTarget.RootID || oldTarget.Branch != newTarget.Branch {
		return pythonruntime.ErrnoEXDEV
	}
	if a.isTargetReadOnly(oldTarget) || a.isTargetReadOnly(newTarget) {
		return pythonruntime.ErrnoEROFS
	}
	if errParent := a.ensureParentDirLocked(ctx, newTarget); errParent != pythonruntime.ErrnoSuccess {
		return errParent
	}

	oldKey := a.canonicalKey(oldTarget)
	newKey := a.canonicalKey(newTarget)
	if oldTarget.Namespace == pythonruntime.NamespaceScratch {
		return a.renameScratchLocked(oldKey, newKey, newTarget)
	}
	return a.renameWorkspaceLocked(ctx, pythonruntime.ParentOperationID(ctx), oldKey, newKey, oldTarget, newTarget)
}

func (a *OverlayAdapter) renameScratchLocked(oldKey, newKey CanonicalKey, newTarget pythonruntime.CanonicalTarget) pythonruntime.Errno {
	n, ok := a.scratch[oldKey]
	if !ok || n.kind == nodeTombstone {
		return pythonruntime.ErrnoENOENT
	}
	if oldKey == newKey {
		return pythonruntime.ErrnoSuccess
	}
	delete(a.scratch, oldKey)
	n.mu.Lock()
	n.target = newTarget
	n.mu.Unlock()
	a.scratch[newKey] = n
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) renameWorkspaceLocked(ctx context.Context, parentOpID string, oldKey, newKey CanonicalKey, oldTarget, newTarget pythonruntime.CanonicalTarget) pythonruntime.Errno {
	oldNode, inOverlay := a.overlay[oldKey]
	if inOverlay && oldNode.kind == nodeTombstone {
		return pythonruntime.ErrnoENOENT
	}
	var snap DocumentSnapshot
	if !inOverlay {
		var snapErrno pythonruntime.Errno
		snap, snapErrno = a.pinHostStateLocked(ctx, oldTarget, PinOriginBlindWrite)
		if snapErrno != pythonruntime.ErrnoSuccess {
			return snapErrno
		}
		if oldKey == newKey {
			_ = snap.Text.Close()
			return pythonruntime.ErrnoSuccess
		}
	}
	if oldKey == newKey {
		return pythonruntime.ErrnoSuccess
	}

	oldExisted := !inOverlay
	if inOverlay {
		var exErrno pythonruntime.Errno
		oldExisted, exErrno = a.hostExistenceLocked(ctx, oldTarget)
		if exErrno != pythonruntime.ErrnoSuccess {
			return exErrno
		}
	}
	if errno := a.pinHostRevisionLocked(ctx, newTarget); errno != pythonruntime.ErrnoSuccess {
		if !inOverlay {
			_ = snap.Text.Close()
		}
		return errno
	}
	if errno := a.dropTextLocked(ctx, newTarget); errno != pythonruntime.ErrnoSuccess {
		if !inOverlay {
			_ = snap.Text.Close()
		}
		return errno
	}

	if !inOverlay {
		if ro, hasRO := a.readObjects[oldKey]; hasRO && !ro.unlinked {
			delete(a.readObjects, oldKey)
			_ = snap.Text.Close()
			orig := snap.Target
			ro.mu.Lock()
			ro.originTarget = &orig
			ro.parentOpID = parentOpID
			if ro.hostPath == "" {
				ro.hostPath = snap.HostPath
			}
			ro.mu.Unlock()
			oldNode = ro
		} else {
			kind := nodeFile
			if snap.IsDir {
				kind = nodeDir
			} else if snap.IsSymlink {
				kind = nodeSymlink
			}
			orig := snap.Target
			_ = snap.Text.Release()
			oldNode = newNodeFromSnapshot(snap, kind, a.now().UTC(), snap.Inode, snap.Text)
			hydrateOverlayDirModTime(a.dirModTime, oldKey, oldNode)
			oldNode.originTarget = &orig
			oldNode.parentOpID = parentOpID
		}
	}
	a.markKeyUnlinkedLocked(newKey)
	if !oldNode.createdInOverlay && oldNode.originTarget == nil {
		orig := oldTarget
		oldNode.originTarget = &orig
	}
	if oldExisted {
		a.overlay[oldKey] = &overlayNode{
			kind:        nodeTombstone,
			target:      oldTarget,
			mutationSeq: a.allocSeqLocked(),
			parentOpID:  parentOpID,
		}
	} else {
		delete(a.overlay, oldKey)
	}

	oldNode.mu.Lock()
	oldNode.target = newTarget
	if parentOpID != "" {
		oldNode.parentOpID = parentOpID
	}
	oldNode.mu.Unlock()
	oldNode.mutationSeq = a.allocSeqLocked()
	a.overlay[newKey] = oldNode
	moveOverlayDirModTime(a.dirModTime, oldKey, newKey)
	now := a.now().UTC()
	touchOverlayParentDir(ctx, a, oldTarget, now)
	touchOverlayParentDir(ctx, a, newTarget, now)

	prev := oldTarget
	a.recordOverlayEventLocked(parentOpID, "rename", newTarget, &prev, oldNode.size(), oldNode.writeOriginFrame)
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Readlink(ctx context.Context, rawPath string) (string, pythonruntime.Errno) {
	target, _, errno := a.resolvePath(rawPath)
	if errno != pythonruntime.ErrnoSuccess {
		return "", errno
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolved, symErrno := a.followSymlinksLocked(ctx, target, false)
	if symErrno != pythonruntime.ErrnoSuccess {
		return "", symErrno
	}
	linkTarget, isLink, rdErrno := a.readlinkSingleLocked(ctx, resolved)
	if rdErrno != pythonruntime.ErrnoSuccess {
		return "", rdErrno
	}
	if !isLink {
		return "", pythonruntime.ErrnoEINVAL
	}
	return linkTarget, pythonruntime.ErrnoSuccess
}
