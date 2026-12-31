package pythondocuments

import (
	"context"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (a *OverlayAdapter) Rename(ctx context.Context, oldPath, newPath string) pythonruntime.Errno {
	oldTarget, errno := a.mounts.resolvePath(oldPath)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	newTarget, errno := a.mounts.resolvePath(newPath)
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
	if a.mounts.isTargetReadOnly(oldTarget) || a.mounts.isTargetReadOnly(newTarget) {
		return pythonruntime.ErrnoEROFS
	}
	if errParent := a.ensureParentDirLocked(ctx, newTarget); errParent != pythonruntime.ErrnoSuccess {
		return errParent
	}

	oldKey := a.mounts.canonicalKey(oldTarget)
	newKey := a.mounts.canonicalKey(newTarget)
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
			a.scratch[a.mounts.canonicalKey(childNewTarget)] = ch.node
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
		childKey := a.mounts.canonicalKey(childTarget)
		if existing, ok := a.overlay[childKey]; ok {
			if existing.kind == nodeDir && existing.host != nil && !existing.materialized {
				if subErr := a.materializeHostSubtreeLocked(ctx, childTarget); subErr != pythonruntime.ErrnoSuccess {
					return subErr
				}
				existing.materialized = true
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
		child := &overlayNode{
			kind:           kind,
			target:         childTarget,
			mode:           ent.Mode,
			modTime:        a.now().UTC(),
			lazyHostTarget: &hostCopy,
			host:           &hostCopy,
		}
		a.overlay[childKey] = child
		if kind == nodeDir {
			// A folder that cannot be read stays unmaterialized, so later
			// operations ask the host again instead of finding it empty.
			if subErr := a.materializeHostSubtreeLocked(ctx, childTarget); subErr != pythonruntime.ErrnoSuccess {
				return subErr
			}
			child.materialized = true
		}
	}
	return pythonruntime.ErrnoSuccess
}

// replaceableLocked reports whether a rename may put an entry of kind at target.
func (a *OverlayAdapter) replaceableLocked(ctx context.Context, kind nodeKind, target pythonruntime.CanonicalTarget) pythonruntime.Errno {
	info, errno := a.statTargetLocked(ctx, target)
	if errno == pythonruntime.ErrnoENOENT {
		return pythonruntime.ErrnoSuccess
	}
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	switch {
	case !info.IsDir && kind == nodeDir:
		return pythonruntime.ErrnoENOTDIR
	case info.IsDir && kind != nodeDir:
		return pythonruntime.ErrnoEISDIR
	case info.IsDir:
		entries, errno := a.readDirLocked(ctx, target)
		if errno == pythonruntime.ErrnoSuccess && len(entries) > 0 {
			return pythonruntime.ErrnoEEXIST
		}
		return errno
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
			if snap.Text != nil {
				_ = snap.Text.Close()
			}
			oldNode = ro
		} else {
			oldNode = newNodeFromSnapshot(snap, snapshotKind(snap), a.now().UTC(), snap.Inode, snap.Text)
			a.keepTextLocked(snap.Text)
			hydrateOverlayDirModTime(a.dirModTime, oldKey, oldNode)
		}
		a.overlay[oldKey] = oldNode
	}
	if sameExactPath {
		return pythonruntime.ErrnoSuccess
	}
	if oldNode.kind == nodeDir && isDescendantKey(newKey, oldKey) {
		return pythonruntime.ErrnoEINVAL
	}

	if oldKey != newKey {
		if errno := a.replaceableLocked(ctx, oldNode.kind, newTarget); errno != pythonruntime.ErrnoSuccess {
			return errno
		}
	}

	// Bring the untouched content of a host folder into the overlay before it
	// moves, so the program finds it at the new path. Settlement still moves
	// the folder in one step.
	if oldNode.kind == nodeDir && oldNode.host != nil && !oldNode.materialized {
		if matErr := a.materializeHostSubtreeLocked(ctx, oldTarget); matErr != pythonruntime.ErrnoSuccess {
			return matErr
		}
		oldNode.materialized = true
	}
	if oldNode.lazyHostTarget != nil {
		_, _ = a.pinHostStateLocked(ctx, *oldNode.lazyHostTarget, PinOriginBlindWrite)
	}
	if oldKey != newKey {
		a.removeLocked(ctx, parentOpID, newKey, newTarget)
		a.overlay[oldKey] = &overlayNode{kind: nodeTombstone, target: oldTarget}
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
			childNewKey := a.mounts.canonicalKey(childNewTarget)
			ch.node.mu.Lock()
			ch.node.target = childNewTarget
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
			a.readObjects[a.mounts.canonicalKey(newROTarget)] = ro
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
