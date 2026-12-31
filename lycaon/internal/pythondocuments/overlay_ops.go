package pythondocuments

import (
	"context"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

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
	}
	a.scratch[k] = n
	return &overlayFile{adapter: a, node: n, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) openWorkspaceLocked(ctx context.Context, parentOpID string, target pythonruntime.CanonicalTarget, req pythonruntime.OpenRequest, isWrite bool) (pythonruntime.GuestFile, pythonruntime.Errno) {
	k := a.canonicalKey(target)
	if ov, inOverlay := a.overlay[k]; inOverlay && ov.kind != nodeTombstone {
		return a.openExistingOverlayNodeLocked(ctx, parentOpID, ov, req, isWrite)
	}

	hostExists := false
	var snap DocumentSnapshot
	if _, isTombstone := a.overlay[k]; !isTombstone && !a.hasShadowingAncestorLocked(k) {
		origin := PinOriginRead
		if isWrite && req.Flags&pythonruntime.OpenRead == 0 {
			origin = PinOriginBlindWrite
		}
		var snapErrno pythonruntime.Errno
		snap, snapErrno = a.pinHostStateLocked(ctx, target, origin)
		if snapErrno == pythonruntime.ErrnoSuccess {
			hostExists = true
		} else if snapErrno != pythonruntime.ErrnoENOENT {
			return nil, snapErrno
		}
	}

	if hostExists {
		return a.openHostSnapshotLocked(parentOpID, k, snap, req, isWrite)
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
		return &overlayFile{adapter: a, node: ov, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
	}
	if req.Flags&pythonruntime.OpenDirectory != 0 {
		return nil, pythonruntime.ErrnoENOTDIR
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
		var relocatedRev *DocumentRevision
		if pin, ok := a.pins.Get(hostTarget); ok {
			a.pins.PinEarliest(ov.target, pin.BaseRevision, pin.Origin)
			revCopy := pin.BaseRevision
			relocatedRev = &revCopy
		}
		if req.Flags&pythonruntime.OpenRead != 0 || !isWrite {
			readOpID = a.recordDocumentReadWitnessLocked(parentOpID, snap, req.OriginFrame)
		}
		now := a.now().UTC()
		baseAt := snapshotAccessTime(snap, now)
		baseMt := snap.ModTime
		if baseMt.IsZero() {
			baseMt = baseAt
		}
		ov.mu.Lock()
		ov.lazyHostTarget = nil
		if relocatedRev != nil {
			ov.relocatedBaseRev = relocatedRev
		}
		if req.Flags&pythonruntime.OpenTruncate == 0 {
			ov.data = append([]byte(nil), snap.Bytes...)
		}
		ov.dataShared = false
		ov.mode = snap.Mode
		ov.accessTime = baseAt
		ov.modTime = baseMt
		ov.dev = snap.Dev
		ov.inode = snap.Inode
		ov.linkTarget = snap.LinkTarget
		ov.mu.Unlock()
	}
	if req.Flags&pythonruntime.OpenTruncate != 0 {
		ov.mu.Lock()
		ov.data = nil
		ov.dataShared = false
		ov.contentModified = true
		ov.modTime = a.now().UTC()
		if ov.writeOriginFrame == nil {
			ov.writeOriginFrame = req.OriginFrame
		}
		if ov.parentOpID == "" {
			ov.parentOpID = parentOpID
		}
		ov.mu.Unlock()
		ov.mutationSeq = a.allocSeqLocked()
		a.recordOverlayEventLocked(parentOpID, "truncate", ov.target, nil, 0, req.OriginFrame)
	}
	return &overlayFile{adapter: a, node: ov, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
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

func newNodeFromSnapshot(snap DocumentSnapshot, kind nodeKind, fallbackTime time.Time, inode uint64, data []byte) *overlayNode {
	baseAt := snapshotAccessTime(snap, fallbackTime)
	baseMt := snap.ModTime
	if baseMt.IsZero() {
		baseMt = baseAt
	}
	if inode == 0 {
		inode = snap.Inode
	}
	return &overlayNode{
		kind:       kind,
		target:     snap.Target,
		data:       data,
		mode:       snap.Mode,
		accessTime: baseAt,
		modTime:    baseMt,
		dev:        snap.Dev,
		inode:      inode,
		linkTarget: snap.LinkTarget,
	}
}

func markKeyUnlinked(readObjects, overlay map[CanonicalKey]*overlayNode, k CanonicalKey) {
	if ro, ok := readObjects[k]; ok {
		ro.mu.Lock()
		ro.unlinked = true
		ro.mu.Unlock()
		delete(readObjects, k)
	}
	if existing, ok := overlay[k]; ok && existing.kind != nodeTombstone {
		existing.mu.Lock()
		existing.unlinked = true
		existing.mu.Unlock()
	}
}

func (a *OverlayAdapter) openHostSnapshotLocked(parentOpID string, k CanonicalKey, snap DocumentSnapshot, req pythonruntime.OpenRequest, isWrite bool) (pythonruntime.GuestFile, pythonruntime.Errno) {
	if req.Flags&(pythonruntime.OpenCreate|pythonruntime.OpenExclusive) == (pythonruntime.OpenCreate | pythonruntime.OpenExclusive) {
		return nil, pythonruntime.ErrnoEEXIST
	}
	if snap.IsDir {
		if isWrite {
			return nil, pythonruntime.ErrnoEISDIR
		}
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			if existing, ok := a.readObjects[k]; ok && !existing.unlinked {
				existing.openReadHandles++
				return &overlayFile{adapter: a, node: existing, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
			}
		}
		dirNode := newNodeFromSnapshot(snap, nodeDir, a.now().UTC(), snap.Inode, nil)
		hydrateOverlayDirModTime(a.dirModTime, k, dirNode)
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			dirNode.openReadHandles = 1
			a.readObjects[k] = dirNode
		}
		return &overlayFile{adapter: a, node: dirNode, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
	}
	if req.Flags&pythonruntime.OpenDirectory != 0 {
		return nil, pythonruntime.ErrnoENOTDIR
	}
	var readOpID string
	if req.Flags&pythonruntime.OpenRead != 0 || !isWrite {
		readOpID = a.recordDocumentReadWitnessLocked(parentOpID, snap, req.OriginFrame)
	}
	if !isWrite {
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			if existing, ok := a.readObjects[k]; ok && !existing.unlinked {
				existing.openReadHandles++
				existing.mu.Lock()
				snapData := existing.data
				existing.dataShared = true
				existing.mu.Unlock()
				return &overlayFile{adapter: a, node: existing, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, readSnapshot: snapData, hasReadSnapshot: true}, pythonruntime.ErrnoSuccess
			}
		}
		roNode := newNodeFromSnapshot(snap, nodeFile, a.now().UTC(), snap.Inode, append([]byte(nil), snap.Bytes...))
		roNode.dataShared = true
		if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
			roNode.openReadHandles = 1
			a.readObjects[k] = roNode
		}
		return &overlayFile{adapter: a, node: roNode, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame, readSnapshot: roNode.data, hasReadSnapshot: true}, pythonruntime.ErrnoSuccess
	}
	var data []byte
	if req.Flags&pythonruntime.OpenTruncate == 0 {
		data = append([]byte(nil), snap.Bytes...)
	}
	var node *overlayNode
	if snap.Target.Namespace == pythonruntime.NamespaceWorkspace {
		if existing, ok := a.readObjects[k]; ok && !existing.unlinked {
			delete(a.readObjects, k)
			existing.mu.Lock()
			existing.data = data
			existing.dataShared = false
			existing.modTime = a.now().UTC()
			existing.contentModified = existing.contentModified || req.Flags&pythonruntime.OpenTruncate != 0
			existing.mutationSeq = a.allocSeqLocked()
			existing.parentOpID = parentOpID
			existing.writeOriginFrame = req.OriginFrame
			existing.mu.Unlock()
			node = existing
		}
	}
	if node == nil {
		now := a.now().UTC()
		node = newNodeFromSnapshot(snap, nodeFile, now, snap.Inode, data)
		node.modTime = now
		node.contentModified = req.Flags&pythonruntime.OpenTruncate != 0
		node.mutationSeq = a.allocSeqLocked()
		node.parentOpID = parentOpID
		node.writeOriginFrame = req.OriginFrame
	}
	a.overlay[k] = node
	if req.Flags&pythonruntime.OpenTruncate != 0 {
		a.recordOverlayEventLocked(parentOpID, "truncate", node.target, nil, 0, req.OriginFrame)
	} else {
		a.recordOverlayEventLocked(parentOpID, "open", node.target, nil, int64(len(data)), req.OriginFrame)
	}
	return &overlayFile{adapter: a, node: node, flags: req.Flags, readOpID: readOpID, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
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
	var replacedMove *overlayNode
	if prev, ok := a.overlay[k]; ok && prev.kind == nodeTombstone {
		replacedMove = prev.movedNode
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
		replacedMove:     replacedMove,
		mutationSeq:      a.allocSeqLocked(),
		parentOpID:       parentOpID,
		writeOriginFrame: req.OriginFrame,
	}
	a.overlay[k] = node
	touchOverlayParentDir(ctx, a, target, now)
	a.recordOverlayEventLocked(parentOpID, "open", target, nil, 0, req.OriginFrame)
	return &overlayFile{adapter: a, node: node, flags: req.Flags, parentOpID: parentOpID, writeOriginFrame: req.OriginFrame}, pythonruntime.ErrnoSuccess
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
	return a.statTargetLocked(ctx, resolved)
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
	return a.readDirLocked(ctx, resolved)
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
	dirKey := a.canonicalKey(target)
	dirRel := dirKey.RelPath
	entryKey := func(name string) string {
		if target.Namespace == pythonruntime.NamespaceWorkspace {
			if r, ok := a.rootsByID[target.RootID]; ok && r.Folding.Folds() {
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
		overlayOnlyDir := (inOverlay && overlayDir.kind == nodeDir && (overlayDir.createdInOverlay || overlayDir.originTarget != nil)) || a.hasShadowingAncestorLocked(dirKey)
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
	k := a.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		a.scratch[k] = node
	} else {
		if prev, ok := a.overlay[k]; ok && prev.kind == nodeTombstone {
			node.replacedMove = prev.movedNode
		}
		_, _ = a.pinHostStateLocked(ctx, target, PinOriginBlindWrite)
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
	info, stErrno := a.statTargetLocked(ctx, target)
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
	existing := a.overlay[k]
	if existing != nil && existing.lazyHostTarget != nil {
		_, _ = a.pinHostStateLocked(ctx, *existing.lazyHostTarget, PinOriginBlindWrite)
		if pin, ok := a.pins.Get(*existing.lazyHostTarget); ok {
			a.pins.PinEarliest(target, pin.BaseRevision, pin.Origin)
		}
	}
	backedByHost := a.existedInHostLocked(ctx, target) || (existing != nil && existing.kind != nodeTombstone && !existing.createdInOverlay && existing.originTarget == nil)
	markKeyUnlinked(a.readObjects, a.overlay, k)
	if backedByHost {
		if _, hasPin := a.pins.Get(target); !hasPin {
			_, _ = a.pinHostStateLocked(ctx, target, PinOriginBlindWrite)
		}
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
	info, stErrno := a.statTargetLocked(ctx, target)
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
	existing := a.overlay[k]
	if existing != nil && existing.lazyHostTarget != nil {
		_, _ = a.pinHostStateLocked(ctx, *existing.lazyHostTarget, PinOriginBlindWrite)
		if pin, ok := a.pins.Get(*existing.lazyHostTarget); ok {
			a.pins.PinEarliest(target, pin.BaseRevision, pin.Origin)
		}
	}
	backedByHost := a.existedInHostLocked(ctx, target) || (existing != nil && existing.kind != nodeTombstone && !existing.createdInOverlay && existing.originTarget == nil)
	markKeyUnlinked(a.readObjects, a.overlay, k)
	if backedByHost {
		if _, hasPin := a.pins.Get(target); !hasPin {
			_, _ = a.pinHostStateLocked(ctx, target, PinOriginBlindWrite)
		}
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

func isDescendantKey(cand, dir CanonicalKey) bool {
	if cand.Namespace != dir.Namespace || cand.RootID != dir.RootID || cand.Branch != dir.Branch || dir.RelPath == "" {
		return false
	}
	return strings.HasPrefix(cand.RelPath, dir.RelPath+"/")
}

func relocateRelPath(rel, oldDir, newDir string) string {
	if oldDir == "" {
		if newDir == "" {
			return rel
		}
		return newDir + "/" + rel
	}
	relParts := strings.Split(rel, "/")
	oldParts := strings.Split(oldDir, "/")
	if len(relParts) <= len(oldParts) {
		return newDir
	}
	suffix := strings.Join(relParts[len(oldParts):], "/")
	if newDir == "" {
		return suffix
	}
	return newDir + "/" + suffix
}

func (a *OverlayAdapter) renameScratchLocked(oldKey, newKey CanonicalKey, newTarget pythonruntime.CanonicalTarget) pythonruntime.Errno {
	n, ok := a.scratch[oldKey]
	if !ok || n.kind == nodeTombstone {
		return pythonruntime.ErrnoENOENT
	}
	oldRel := cleanRelPath(n.target.RelPath)
	newRel := cleanRelPath(newTarget.RelPath)
	if oldRel == newRel {
		return pythonruntime.ErrnoSuccess
	}
	if n.kind == nodeDir && isDescendantKey(newKey, oldKey) {
		return pythonruntime.ErrnoEINVAL
	}
	delete(a.scratch, oldKey)
	n.mu.Lock()
	n.target = newTarget
	n.mu.Unlock()
	a.scratch[newKey] = n
	if n.kind == nodeDir {
		type movedChild struct {
			oldK CanonicalKey
			node *overlayNode
		}
		var children []movedChild
		for k, child := range a.scratch {
			if isDescendantKey(k, oldKey) {
				children = append(children, movedChild{oldK: k, node: child})
			}
		}
		for _, ch := range children {
			delete(a.scratch, ch.oldK)
			childNewTarget := ch.node.target
			childNewTarget.RelPath = relocateRelPath(cleanRelPath(ch.node.target.RelPath), oldRel, newRel)
			ch.node.mu.Lock()
			ch.node.target = childNewTarget
			ch.node.mu.Unlock()
			a.scratch[a.canonicalKey(childNewTarget)] = ch.node
		}
	}
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) materializeHostSubtreeLocked(ctx context.Context, dirTarget pythonruntime.CanonicalTarget) pythonruntime.Errno {
	if a.store == nil || dirTarget.Namespace != pythonruntime.NamespaceWorkspace {
		return pythonruntime.ErrnoSuccess
	}
	entries, errno := a.store.ListDir(ctx, dirTarget)
	if errno != pythonruntime.ErrnoSuccess {
		if errno == pythonruntime.ErrnoENOENT {
			return pythonruntime.ErrnoSuccess
		}
		return errno
	}
	for _, ent := range entries {
		childTarget := dirTarget
		if dirTarget.RelPath == "" {
			childTarget.RelPath = ent.Name
		} else {
			childTarget.RelPath = dirTarget.RelPath + "/" + ent.Name
		}
		childKey := a.canonicalKey(childTarget)
		if existing, ok := a.overlay[childKey]; ok {
			if existing.kind == nodeDir && !existing.createdInOverlay && existing.originTarget == nil {
				if subErr := a.materializeHostSubtreeLocked(ctx, childTarget); subErr != pythonruntime.ErrnoSuccess {
					return subErr
				}
			}
			continue
		}
		kind := nodeFile
		if ent.IsDir {
			kind = nodeDir
		} else if ent.IsSymlink {
			kind = nodeSymlink
		}
		hostCopy := childTarget
		a.overlay[childKey] = &overlayNode{
			kind:           kind,
			target:         childTarget,
			mode:           ent.Mode,
			modTime:        a.now().UTC(),
			lazyHostTarget: &hostCopy,
		}
		if kind == nodeDir {
			if subErr := a.materializeHostSubtreeLocked(ctx, childTarget); subErr != pythonruntime.ErrnoSuccess {
				return subErr
			}
		}
	}
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) renameWorkspaceLocked(ctx context.Context, parentOpID string, oldKey, newKey CanonicalKey, oldTarget, newTarget pythonruntime.CanonicalTarget) pythonruntime.Errno {
	oldNode, inOverlay := a.overlay[oldKey]
	if inOverlay && oldNode.kind == nodeTombstone {
		return pythonruntime.ErrnoENOENT
	}
	sameExactPath := oldTarget.RootID == newTarget.RootID &&
		oldTarget.Branch == newTarget.Branch &&
		cleanRelPath(oldTarget.RelPath) == cleanRelPath(newTarget.RelPath)
	if !inOverlay {
		if a.hasShadowingAncestorLocked(oldKey) {
			return pythonruntime.ErrnoENOENT
		}
		snap, snapErrno := a.pinHostStateLocked(ctx, oldTarget, PinOriginBlindWrite)
		if snapErrno != pythonruntime.ErrnoSuccess {
			return snapErrno
		}
		if sameExactPath {
			return pythonruntime.ErrnoSuccess
		}
		if ro, hasRO := a.readObjects[oldKey]; hasRO && !ro.unlinked {
			delete(a.readObjects, oldKey)
			orig := snap.Target
			ro.mu.Lock()
			ro.originTarget = &orig
			ro.parentOpID = parentOpID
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
			oldNode = newNodeFromSnapshot(snap, kind, a.now().UTC(), snap.Inode, append([]byte(nil), snap.Bytes...))
			hydrateOverlayDirModTime(a.dirModTime, oldKey, oldNode)
			oldNode.originTarget = &orig
			oldNode.parentOpID = parentOpID
		}
	}
	if sameExactPath {
		return pythonruntime.ErrnoSuccess
	}
	if oldNode.kind == nodeDir && isDescendantKey(newKey, oldKey) {
		return pythonruntime.ErrnoEINVAL
	}

	// For existing host directories, materialize untouched host descendants
	// before moving so post-rename reads/stats inside Python see them under
	// newTarget while settlement still uses the single directory PublishMove.
	if oldNode.kind == nodeDir && a.existedInHostLocked(ctx, oldTarget) {
		if matErr := a.materializeHostSubtreeLocked(ctx, oldTarget); matErr != pythonruntime.ErrnoSuccess {
			return matErr
		}
	}

	_, _ = a.pinHostStateLocked(ctx, newTarget, PinOriginBlindWrite)
	if oldNode.lazyHostTarget != nil {
		_, _ = a.pinHostStateLocked(ctx, *oldNode.lazyHostTarget, PinOriginBlindWrite)
		if pin, ok := a.pins.Get(*oldNode.lazyHostTarget); ok {
			a.pins.PinEarliest(oldTarget, pin.BaseRevision, pin.Origin)
			revCopy := pin.BaseRevision
			oldNode.mu.Lock()
			oldNode.relocatedBaseRev = &revCopy
			oldNode.mu.Unlock()
		}
	}
	if oldKey != newKey {
		if roDst, hasRO := a.readObjects[newKey]; hasRO {
			roDst.mu.Lock()
			roDst.unlinked = true
			roDst.mu.Unlock()
			delete(a.readObjects, newKey)
		}
	}
	if !oldNode.createdInOverlay && oldNode.originTarget == nil {
		orig := oldTarget
		oldNode.originTarget = &orig
	}
	if oldKey != newKey {
		isOriginKey := oldNode.originTarget != nil && a.canonicalKey(*oldNode.originTarget) == oldKey
		if a.existedInHostLocked(ctx, oldTarget) || isOriginKey {
			var tombMode fs.FileMode
			if oldNode.kind == nodeDir {
				tombMode = fs.ModeDir
			}
			var linkedMove *overlayNode
			if isOriginKey {
				linkedMove = oldNode
			}
			a.overlay[oldKey] = &overlayNode{
				kind:        nodeTombstone,
				target:      oldTarget,
				mode:        tombMode,
				mutationSeq: a.allocSeqLocked(),
				parentOpID:  parentOpID,
				movedNode:   linkedMove,
			}
		} else {
			delete(a.overlay, oldKey)
		}
	}

	oldNode.mu.Lock()
	oldNode.target = newTarget
	oldNode.replacedMove = nil
	if parentOpID != "" {
		oldNode.parentOpID = parentOpID
	}
	oldNode.mu.Unlock()
	oldNode.mutationSeq = a.allocSeqLocked()
	a.overlay[newKey] = oldNode
	moveOverlayDirModTime(a.dirModTime, oldKey, newKey)

	if oldNode.kind == nodeDir {
		oldRel := cleanRelPath(oldTarget.RelPath)
		newRel := cleanRelPath(newTarget.RelPath)
		// Move all overlay descendants (preserving relative order by mutationSeq).
		type movedChild struct {
			oldK CanonicalKey
			node *overlayNode
		}
		var children []movedChild
		for k, child := range a.overlay {
			if isDescendantKey(k, oldKey) {
				children = append(children, movedChild{oldK: k, node: child})
			}
		}
		sort.Slice(children, func(i, j int) bool {
			if children[i].node.mutationSeq != children[j].node.mutationSeq {
				return children[i].node.mutationSeq < children[j].node.mutationSeq
			}
			return children[i].oldK.RelPath < children[j].oldK.RelPath
		})
		for _, ch := range children {
			delete(a.overlay, ch.oldK)
			childOldTarget := ch.node.target
			childNewTarget := childOldTarget
			childNewTarget.RelPath = relocateRelPath(cleanRelPath(childOldTarget.RelPath), oldRel, newRel)
			childNewKey := a.canonicalKey(childNewTarget)
			// Carry earliest pin from old child path to new child path so
			// settlement writes/deletes match the moved host file's revision.
			// Also capture it on the node so an older pin from a different
			// directory previously read at childNewTarget cannot override it.
			var relocatedRev *DocumentRevision
			if pin, ok := a.pins.Get(childOldTarget); ok {
				a.pins.PinEarliest(childNewTarget, pin.BaseRevision, pin.Origin)
				revCopy := pin.BaseRevision
				relocatedRev = &revCopy
			}
			ch.node.mu.Lock()
			ch.node.target = childNewTarget
			if relocatedRev != nil && ch.node.relocatedBaseRev == nil {
				ch.node.relocatedBaseRev = relocatedRev
			}
			if ch.node.originTarget != nil && isDescendantKey(a.canonicalKey(*ch.node.originTarget), oldKey) {
				// Relocate the child's own move origin under the renamed parent
				// so settlement executes the parent move first and then the child move.
				oldOrigin := *ch.node.originTarget
				newOrigin := oldOrigin
				newOrigin.RelPath = relocateRelPath(cleanRelPath(oldOrigin.RelPath), oldRel, newRel)
				if pin, ok := a.pins.Get(oldOrigin); ok {
					a.pins.PinEarliest(newOrigin, pin.BaseRevision, pin.Origin)
				}
				ch.node.originTarget = &newOrigin
			}
			ch.node.mu.Unlock()
			ch.node.mutationSeq = a.allocSeqLocked()
			a.overlay[childNewKey] = ch.node
		}
		// Move open read objects under the renamed directory.
		var roKeys []CanonicalKey
		for k := range a.readObjects {
			if isDescendantKey(k, oldKey) {
				roKeys = append(roKeys, k)
			}
		}
		for _, rk := range roKeys {
			ro := a.readObjects[rk]
			delete(a.readObjects, rk)
			newROTarget := ro.target
			newROTarget.RelPath = relocateRelPath(cleanRelPath(ro.target.RelPath), oldRel, newRel)
			ro.mu.Lock()
			ro.target = newROTarget
			ro.mu.Unlock()
			a.readObjects[a.canonicalKey(newROTarget)] = ro
		}
		// Move tracked directory modtimes under the renamed directory.
		var mtKeys []CanonicalKey
		for k := range a.dirModTime {
			if isDescendantKey(k, oldKey) {
				mtKeys = append(mtKeys, k)
			}
		}
		for _, mk := range mtKeys {
			mt := a.dirModTime[mk]
			delete(a.dirModTime, mk)
			newMTKey := mk
			newMTKey.RelPath = relocateRelPath(mk.RelPath, oldKey.RelPath, newKey.RelPath)
			a.dirModTime[newMTKey] = mt
		}
	}

	now := a.now().UTC()
	touchOverlayParentDir(ctx, a, oldTarget, now)
	touchOverlayParentDir(ctx, a, newTarget, now)

	prev := oldTarget
	a.recordOverlayEventLocked(parentOpID, "rename", newTarget, &prev, int64(len(oldNode.data)), oldNode.writeOriginFrame)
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
