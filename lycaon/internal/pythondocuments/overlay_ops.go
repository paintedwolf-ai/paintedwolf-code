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
	target, errno := a.mounts.resolvePath(req.Path)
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

	if req.Flags.ReadsExistingContent() {
		ctx = withPathUse(ctx, PathContent)
	} else {
		ctx = withPathUse(ctx, PathReplace)
	}

	a.mu.Lock()
	defer a.mu.Unlock()

	followFinal := req.Flags&pythonruntime.OpenNoFollow == 0
	resolved, symErrno := a.followSymlinksLocked(ctx, target, followFinal)
	if symErrno != pythonruntime.ErrnoSuccess {
		return nil, symErrno
	}
	target = resolved
	if isWrite && a.mounts.isTargetReadOnly(target) {
		return nil, pythonruntime.ErrnoEROFS
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)

	if target.Namespace == pythonruntime.NamespaceScratch {
		return a.openScratchLocked(ctx, parentOpID, target, req)
	}
	return a.openWorkspaceLocked(ctx, parentOpID, target, req, isWrite)
}

func (a *OverlayAdapter) openScratchLocked(ctx context.Context, parentOpID string, target pythonruntime.CanonicalTarget, req pythonruntime.OpenRequest) (pythonruntime.GuestFile, pythonruntime.Errno) {
	k := a.mounts.canonicalKey(target)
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
	k := a.mounts.canonicalKey(target)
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
	if _, isTombstone := a.overlay[k]; !isTombstone && !a.hasShadowingAncestorLocked(k) {
		origin := PinOriginRead
		truncate := req.Flags&pythonruntime.OpenTruncate != 0
		if truncate || isWrite && !req.Flags.ReadsExistingContent() {
			origin = PinOriginBlindWrite
		}
		if req.Flags.ReadsExistingContent() && a.store != nil {
			if errno := a.store.AdmitText(target); errno != pythonruntime.ErrnoSuccess {
				return nil, errno
			}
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
	// A rename takes the text along, so the file's first place decides.
	if req.Flags.ReadsExistingContent() && a.store != nil && ov.host != nil && (ov.keptHostContent || ov.lazyHostTarget != nil) {
		if errno := a.store.AdmitText(*ov.host); errno != pythonruntime.ErrnoSuccess {
			return nil, errno
		}
	}
	var readOpID string
	if ov.lazyHostTarget != nil {
		hostTarget := *ov.lazyHostTarget
		origin := PinOriginRead
		if isWrite && req.Flags&pythonruntime.OpenRead == 0 {
			origin = PinOriginBlindWrite
		}
		snap, snapErrno := a.pinHostStateLocked(ctx, hostTarget, origin)
		if snapErrno != pythonruntime.ErrnoSuccess {
			return nil, snapErrno
		}
		if req.Flags&pythonruntime.OpenRead != 0 || !isWrite {
			readOpID = a.recordDocumentReadWitnessLocked(ctx, parentOpID, snap, req.OriginFrame)
		}
		now := a.now().UTC()
		baseAt := snapshotAccessTime(snap, now)
		baseMt := snap.ModTime
		if baseMt.IsZero() {
			baseMt = baseAt
		}
		var oldText *Text
		ov.mu.Lock()
		ov.lazyHostTarget = nil
		if req.Flags&pythonruntime.OpenTruncate == 0 {
			oldText = ov.text
			ov.data, ov.text = nil, snap.Text
			a.keepTextLocked(snap.Text)
		} else if snap.Text != nil {
			_ = snap.Text.Close()
		}
		ov.mode = snap.Mode
		if !ov.atimeExplicit {
			ov.accessTime = baseAt
		}
		if !ov.mtimeExplicit {
			ov.modTime = baseMt
		}
		ov.dev = snap.Dev
		ov.inode = snap.Inode
		ov.linkTarget = snap.LinkTarget
		if ov.hostPath == "" {
			ov.hostPath = snap.HostPath
		}
		if !ov.contentModified && req.Flags&pythonruntime.OpenTruncate == 0 {
			ov.keptHostContent = ov.kind == nodeFile
		}
		ov.mu.Unlock()
		a.releaseTextLocked(oldText)
	}
	if req.Flags.ReadsExistingContent() && ov.hostPath != "" && ov.keptHostContent {
		if errno := a.hostContent.open(ctx, a.hostPathOf(req.Path), ov.hostPath); errno != pythonruntime.ErrnoSuccess {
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
	return &overlayFile{adapter: a, node: ov, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, currentOrigins: func() evidence.ExternalContent { return evidence.CurrentContentOrigins(ctx) }}, pythonruntime.ErrnoSuccess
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
	host := snap.Target
	return &overlayNode{
		kind:            kind,
		target:          snap.Target,
		host:            &host,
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
		var oldText *Text
		if existing.openHandles <= 0 {
			oldText = existing.text
			existing.text = nil
		}
		existing.mu.Unlock()
		a.releaseTextLocked(oldText)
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
		if errno := a.hostContent.open(ctx, a.hostPathOf(req.Path), snap.HostPath); errno != pythonruntime.ErrnoSuccess {
			_ = snap.Text.Close()
			return nil, errno
		}
		readOpID = a.recordDocumentReadWitnessLocked(ctx, parentOpID, snap, req.OriginFrame)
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
	a.recordVanishedLocked(parentOpID, k, target)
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
	target, errno := a.mounts.resolvePath(rawPath)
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
	target, errno := a.mounts.resolvePath(rawPath)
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
	if errno != pythonruntime.ErrnoSuccess || resolved.Namespace != pythonruntime.NamespaceWorkspace {
		return entries, errno
	}
	return slices.DeleteFunc(entries, func(entry pythonruntime.DirEntry) bool {
		child := resolved
		child.RelPath = path.Join(cleanRelPath(resolved.RelPath), entry.Name)
		if node, inOverlay := a.overlay[a.mounts.canonicalKey(child)]; inOverlay {
			untouched := node.untouched()
			if untouched == nil {
				return false
			}
			child = *untouched
		}
		return a.hostContent.hides(a.mounts.root(child.RootID, child.Branch).hostPath(child.RelPath))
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
	dirKey := a.mounts.canonicalKey(target)
	dirRel := dirKey.RelPath
	entryKey := func(name string) string {
		if target.Namespace == pythonruntime.NamespaceWorkspace {
			if r, ok := a.mounts.rootsByID[target.RootID]; ok && r.Folding.Folds() {
				return r.Folding.RelKey(name)
			}
		}
		return name
	}

	var layer map[CanonicalKey]*overlayNode
	switch target.Namespace {
	case pythonruntime.NamespaceScratch:
		layer = a.scratch
	case pythonruntime.NamespaceWorkspace:
		layer = a.overlay
	case pythonruntime.NamespaceRuntime, pythonruntime.NamespacePackages, pythonruntime.NamespaceNullDevice:
	}

	if target.Namespace == pythonruntime.NamespaceWorkspace && a.store != nil {
		overlayDir, inOverlay := a.overlay[dirKey]
		overlayOnlyDir := (inOverlay && overlayDir.kind == nodeDir && (overlayDir.createdInOverlay || overlayDir.materialized)) || a.hasShadowingAncestorLocked(dirKey)
		if !overlayOnlyDir {
			hostEntries, hostErrno := a.store.ListDir(ctx, target)
			if hostErrno != pythonruntime.ErrnoSuccess {
				return nil, hostErrno
			}
			for _, e := range hostEntries {
				merged[entryKey(e.Name)] = e
			}
		}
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
		realName := path.Base(n.target.RelPath)
		if realName == "" || realName == "." || realName == "/" {
			realName = path.Base(k.RelPath)
		}
		mk := entryKey(realName)
		if n.kind == nodeTombstone {
			delete(merged, mk)
			continue
		}
		// Opening a file under another spelling does not rename it.
		if onHost, ok := merged[mk]; ok && n.host != nil && n.host.RelPath == n.target.RelPath {
			realName = onHost.Name
		}
		merged[mk] = pythonruntime.DirEntry{
			Name:      realName,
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
	ctx = withPathUse(ctx, PathReplace)
	target, errno := a.mounts.resolvePath(rawPath)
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
	if a.mounts.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}
	switch _, stErrno := a.statTargetLocked(ctx, target); stErrno {
	case pythonruntime.ErrnoSuccess:
		return pythonruntime.ErrnoEEXIST
	case pythonruntime.ErrnoENOENT:
	default:
		return stErrno
	}
	if parentErrno := a.ensureParentDirLocked(ctx, target); parentErrno != pythonruntime.ErrnoSuccess {
		return parentErrno
	}
	modeExplicit := perm != 0
	if perm == 0 {
		perm = 0o755
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)
	node := &overlayNode{
		kind:             nodeDir,
		target:           target,
		mode:             perm | fs.ModeDir,
		modeExplicit:     modeExplicit,
		modTime:          a.now().UTC(),
		inode:            a.allocInodeLocked(),
		createdInOverlay: true,
		mutationSeq:      a.allocSeqLocked(),
		parentOpID:       parentOpID,
	}
	k := a.mounts.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		a.scratch[k] = node
	} else {
		if errno := a.pinHostRevisionLocked(ctx, target); errno != pythonruntime.ErrnoSuccess {
			return errno
		}
		a.recordVanishedLocked(parentOpID, k, target)
		delete(a.dirModTime, k)
		a.overlay[k] = node
		touchOverlayParentDir(ctx, a, target, node.modTime)
		a.recordOverlayEventLocked(parentOpID, pythonruntime.WorkspaceMkdir, target, nil, 0, nil)
	}
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Unlink(ctx context.Context, rawPath string) pythonruntime.Errno {
	ctx = withPathUse(ctx, PathReplace)
	target, errno := a.mounts.resolvePath(rawPath)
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
	if a.mounts.isTargetReadOnly(target) {
		return pythonruntime.ErrnoEROFS
	}
	info, fromHost, stErrno := a.statTargetWithHostLocked(ctx, target)
	if stErrno != pythonruntime.ErrnoSuccess {
		return stErrno
	}
	if info.IsDir {
		return pythonruntime.ErrnoEISDIR
	}
	k := a.mounts.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		delete(a.scratch, k)
		return pythonruntime.ErrnoSuccess
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)
	existed := fromHost
	if !existed && !a.hasShadowingAncestorLocked(k) {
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
	a.removeLocked(ctx, parentOpID, k, target)
	touchOverlayParentDir(ctx, a, target, a.now().UTC())
	a.recordOverlayEventLocked(parentOpID, "unlink", target, nil, 0, nil)
	return pythonruntime.ErrnoSuccess
}

// removeLocked takes the entry at target out of the overlay view. What the
// program found there on the host is noted for settlement.
func (a *OverlayAdapter) removeLocked(ctx context.Context, parentOpID string, k CanonicalKey, target pythonruntime.CanonicalTarget) {
	node := a.overlay[k]
	if node == nil && !a.hasShadowingAncestorLocked(k) {
		if snap, errno := a.pinHostStateLocked(ctx, target, PinOriginBlindWrite); errno == pythonruntime.ErrnoSuccess {
			_ = snap.Text.Close()
			node = newNodeFromSnapshot(snap, snapshotKind(snap), a.now().UTC(), snap.Inode, nil)
		} else {
			a.recordVanishedLocked(parentOpID, k, target)
		}
	}
	a.removeNodeLocked(ctx, parentOpID, k, target, node)
}

func (a *OverlayAdapter) removeNodeLocked(ctx context.Context, parentOpID string, k CanonicalKey, target pythonruntime.CanonicalTarget, node *overlayNode) {
	if node != nil && node.kind != nodeTombstone {
		if node.lazyHostTarget != nil {
			_ = a.pinHostRevisionLocked(ctx, *node.lazyHostTarget)
		}
		a.recordRemovalLocked(node, parentOpID)
	}
	a.markKeyUnlinkedLocked(k)
	a.overlay[k] = &overlayNode{kind: nodeTombstone, target: target}
}

// recordVanishedLocked handles a new entry at a path where the program saw a
// file that somebody else has removed since. Settlement then expects that file
// and reports the conflict.
func (a *OverlayAdapter) recordVanishedLocked(parentOpID string, k CanonicalKey, target pythonruntime.CanonicalTarget) {
	if _, inOverlay := a.overlay[k]; inOverlay || a.hasShadowingAncestorLocked(k) {
		return
	}
	a.recordRemovalLocked(&overlayNode{kind: nodeFile, target: target, host: &target}, parentOpID)
}

func snapshotKind(snap DocumentSnapshot) nodeKind {
	switch {
	case snap.IsDir:
		return nodeDir
	case snap.IsSymlink:
		return nodeSymlink
	}
	return nodeFile
}

func (a *OverlayAdapter) Rmdir(ctx context.Context, rawPath string) pythonruntime.Errno {
	ctx = withPathUse(ctx, PathReplace)
	target, errno := a.mounts.resolvePath(rawPath)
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
	if a.mounts.isTargetReadOnly(target) {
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
	k := a.mounts.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		delete(a.scratch, k)
		return pythonruntime.ErrnoSuccess
	}
	parentOpID := pythonruntime.ParentOperationID(ctx)
	existed := fromHost
	if !existed && !a.hasShadowingAncestorLocked(k) {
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
	a.removeLocked(ctx, parentOpID, k, target)
	delete(a.dirModTime, k)
	touchOverlayParentDir(ctx, a, target, a.now().UTC())
	a.recordOverlayEventLocked(parentOpID, "rmdir", target, nil, 0, nil)
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) Readlink(ctx context.Context, rawPath string) (string, pythonruntime.Errno) {
	target, errno := a.mounts.resolvePath(rawPath)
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
