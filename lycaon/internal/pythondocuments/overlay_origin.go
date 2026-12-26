package pythondocuments

import (
	"context"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (a *OverlayAdapter) hostOriginForTargetLocked(target pythonruntime.CanonicalTarget) (pythonruntime.CanonicalTarget, bool) {
	return hostOriginForOverlay(a.overlay, a.canonicalKey, target)
}

func (a *OverlayAdapter) hostSlotOriginLocked(target pythonruntime.CanonicalTarget) (pythonruntime.CanonicalTarget, bool) {
	if target.Namespace != pythonruntime.NamespaceWorkspace {
		return target, true
	}
	rel := cleanRelPath(target.RelPath)
	if rel == "" {
		return target, true
	}
	return hostOriginFromOverlayAncestors(a.overlay, a.canonicalKey, target, rel)
}

// hostOriginForOverlay answers where a workspace target currently comes from on
// disk given the overlay's active directory renames, new directories, and
// tombstones. It returns (zero, false) when the path or an ancestor was created
// in the overlay or removed so no host object exists there.
func hostOriginForOverlay(
	overlay map[CanonicalKey]*overlayNode,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	target pythonruntime.CanonicalTarget,
) (pythonruntime.CanonicalTarget, bool) {
	if target.Namespace != pythonruntime.NamespaceWorkspace {
		return target, true
	}
	rel := cleanRelPath(target.RelPath)
	if rel == "" {
		return target, true
	}
	k := keyFn(target)
	if n, ok := overlay[k]; ok {
		if n.kind == nodeTombstone {
			if n.originTarget != nil {
				return *n.originTarget, true
			}
			return pythonruntime.CanonicalTarget{}, false
		}
		if n.createdInOverlay {
			return pythonruntime.CanonicalTarget{}, false
		}
		if n.originTarget != nil {
			return *n.originTarget, true
		}
	}
	return hostOriginFromOverlayAncestors(overlay, keyFn, target, rel)
}

func hostOriginFromOverlayAncestors(
	overlay map[CanonicalKey]*overlayNode,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	target pythonruntime.CanonicalTarget,
	rel string,
) (pythonruntime.CanonicalTarget, bool) {
	cur := rel
	for {
		parent := path.Dir(cur)
		if parent == "." || parent == "" || parent == cur {
			return target, true
		}
		anc := target
		anc.RelPath = parent
		if n, ok := overlay[keyFn(anc)]; ok {
			if n.kind == nodeTombstone || n.kind != nodeDir || n.createdInOverlay {
				return pythonruntime.CanonicalTarget{}, false
			}
			if n.originTarget != nil {
				suffix := strings.TrimPrefix(rel, parent+"/")
				mapped := *n.originTarget
				mapped.RelPath = joinRelPath(mapped.RelPath, suffix)
				return mapped, true
			}
		}
		cur = parent
	}
}

func joinRelPath(base, suffix string) string {
	if base == "" {
		return suffix
	}
	if suffix == "" {
		return base
	}
	return base + "/" + suffix
}

func hostPathExists(
	ctx context.Context,
	pins *RevisionPinTable,
	store DocumentStore,
	hostTarget pythonruntime.CanonicalTarget,
) bool {
	if hostTarget.Namespace != pythonruntime.NamespaceWorkspace {
		return false
	}
	if pin, ok := pins.Get(hostTarget); ok {
		return !pin.BaseRevision.Absent
	}
	if store == nil {
		return false
	}
	_, errno := store.StatDocument(ctx, hostTarget)
	return errno == pythonruntime.ErrnoSuccess
}

func recordDiskRemoval(
	removals map[CanonicalKey]*diskRemoval,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	origin pythonruntime.CanonicalTarget,
	mode fs.FileMode,
	seq uint64,
	parentOpID string,
	wFrame *pythonruntime.DeclaredFrame,
	fcFrame *pythonruntime.DeclaredFrame,
) {
	k := keyFn(origin)
	if existing, ok := removals[k]; ok {
		if existing.mode == 0 && mode != 0 {
			existing.mode = mode
		}
		return
	}
	removals[k] = &diskRemoval{
		origin:           origin,
		mode:             mode,
		seq:              seq,
		parentOpID:       parentOpID,
		writeOriginFrame: wFrame,
		flushCloseFrame:  fcFrame,
	}
}

func clearOverlayDescendants(
	overlay map[CanonicalKey]*overlayNode,
	readObjects map[CanonicalKey]*overlayNode,
	dirModTime map[CanonicalKey]time.Time,
	parentKey CanonicalKey,
) {
	for k, n := range overlay {
		if isStrictDescendantKey(parentKey, k) {
			n.mu.Lock()
			n.unlinked = true
			n.mu.Unlock()
			delete(overlay, k)
		}
	}
	for k, ro := range readObjects {
		if isStrictDescendantKey(parentKey, k) {
			ro.mu.Lock()
			ro.unlinked = true
			ro.mu.Unlock()
			delete(readObjects, k)
		}
	}
	for k := range dirModTime {
		if isStrictDescendantKey(parentKey, k) {
			delete(dirModTime, k)
		}
	}
}

func carryOverlayDescendants(
	overlay map[CanonicalKey]*overlayNode,
	readObjects map[CanonicalKey]*overlayNode,
	dirModTime map[CanonicalKey]time.Time,
	keyFn func(pythonruntime.CanonicalTarget) CanonicalKey,
	oldKey CanonicalKey,
	newTarget pythonruntime.CanonicalTarget,
	movedDirHasHostOrigin bool,
) {
	type carried struct {
		oldKey    CanonicalKey
		newKey    CanonicalKey
		newTarget pythonruntime.CanonicalTarget
		node      *overlayNode
		origin    *pythonruntime.CanonicalTarget
	}
	var moved []carried
	var dropped []CanonicalKey
	for k, n := range overlay {
		if !isStrictDescendantKey(oldKey, k) {
			continue
		}
		if n.kind == nodeTombstone && !movedDirHasHostOrigin {
			dropped = append(dropped, k)
			continue
		}
		suffix := strings.TrimPrefix(k.RelPath, oldKey.RelPath+"/")
		if oldKey.RelPath == "" {
			suffix = k.RelPath
		}
		dstTarget := newTarget
		dstTarget.RelPath = joinRelPath(cleanRelPath(newTarget.RelPath), suffix)
		dstTarget.DocumentID = ""
		dstTarget.EntryID = ""
		var origCopy *pythonruntime.CanonicalTarget
		n.mu.Lock()
		existingOrig := n.originTarget
		created := n.createdInOverlay
		curTarget := n.target
		n.mu.Unlock()
		if existingOrig != nil {
			c := *existingOrig
			origCopy = &c
		} else if !created && n.kind != nodeTombstone {
			if hostOrig, ok := hostOriginForOverlay(overlay, keyFn, curTarget); ok {
				c := hostOrig
				origCopy = &c
			}
		}
		moved = append(moved, carried{
			oldKey:    k,
			newKey:    keyFn(dstTarget),
			newTarget: dstTarget,
			node:      n,
			origin:    origCopy,
		})
	}
	for _, dk := range dropped {
		delete(overlay, dk)
	}
	for _, m := range moved {
		delete(overlay, m.oldKey)
	}
	for _, m := range moved {
		m.node.mu.Lock()
		m.node.target = m.newTarget
		if m.origin != nil && m.node.originTarget == nil {
			m.node.originTarget = m.origin
		}
		m.node.mu.Unlock()
		overlay[m.newKey] = m.node
	}

	type movedRO struct {
		oldKey    CanonicalKey
		newKey    CanonicalKey
		newTarget pythonruntime.CanonicalTarget
		node      *overlayNode
	}
	var roMoved []movedRO
	for k, ro := range readObjects {
		if !isStrictDescendantKey(oldKey, k) {
			continue
		}
		suffix := strings.TrimPrefix(k.RelPath, oldKey.RelPath+"/")
		if oldKey.RelPath == "" {
			suffix = k.RelPath
		}
		dstTarget := newTarget
		dstTarget.RelPath = joinRelPath(cleanRelPath(newTarget.RelPath), suffix)
		roMoved = append(roMoved, movedRO{oldKey: k, newKey: keyFn(dstTarget), newTarget: dstTarget, node: ro})
	}
	for _, m := range roMoved {
		delete(readObjects, m.oldKey)
	}
	for _, m := range roMoved {
		m.node.mu.Lock()
		m.node.target = m.newTarget
		m.node.mu.Unlock()
		readObjects[m.newKey] = m.node
	}

	type movedMT struct {
		oldKey CanonicalKey
		newKey CanonicalKey
		mt     time.Time
	}
	var mtMoved []movedMT
	for k, mt := range dirModTime {
		if !isStrictDescendantKey(oldKey, k) {
			continue
		}
		suffix := strings.TrimPrefix(k.RelPath, oldKey.RelPath+"/")
		if oldKey.RelPath == "" {
			suffix = k.RelPath
		}
		dstTarget := newTarget
		dstTarget.RelPath = joinRelPath(cleanRelPath(newTarget.RelPath), suffix)
		mtMoved = append(mtMoved, movedMT{oldKey: k, newKey: keyFn(dstTarget), mt: mt})
	}
	for _, m := range mtMoved {
		delete(dirModTime, m.oldKey)
	}
	for _, m := range mtMoved {
		dirModTime[m.newKey] = m.mt
	}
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
