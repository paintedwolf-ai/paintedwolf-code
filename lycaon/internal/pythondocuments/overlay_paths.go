package pythondocuments

import (
	"context"
	"io/fs"
	"path"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/pythonruntime"
)

func (a *OverlayAdapter) resolvePath(raw string) (pythonruntime.CanonicalTarget, RootSpec, pythonruntime.Errno) {
	// Preserve exact filename bytes (including leading/trailing whitespace and
	// literal "@" names).
	if raw == "" {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, pythonruntime.ErrnoENOENT
	}
	if raw == "/dev/null" {
		return pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceNullDevice}, RootSpec{}, pythonruntime.ErrnoSuccess
	}

	// Host-spelled absolute paths match the most specific mounted RootSpec
	// (rejecting reserved subtrees, blocked collisions, and shared temp).
	if strings.HasPrefix(raw, "/") {
		if target, root, matched, errno := matchAbsoluteGuestPath(a.mountList, a.blockedPaths, a.sharedTempPath, raw); matched {
			return target, root, errno
		}
		return pythonruntime.CanonicalTarget{}, RootSpec{}, pythonruntime.ErrnoEACCES
	}

	// Relative path against the default root (used by direct OverlayAdapter
	// callers without a RootAdapter wrapper).
	cleaned, ok := cleanConfinedRel(raw)
	if !ok {
		return pythonruntime.CanonicalTarget{}, RootSpec{}, pythonruntime.ErrnoEACCES
	}
	if a.defaultRoot.GuestPath != "" {
		joined := a.defaultRoot.GuestPath
		if cleaned != "" {
			if joined == "/" {
				joined = "/" + cleaned
			} else {
				joined = joined + "/" + cleaned
			}
		}
		if target, root, matched, errno := matchAbsoluteGuestPath(a.mountList, a.blockedPaths, a.sharedTempPath, joined); matched {
			return target, root, errno
		}
	}
	return pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    a.defaultRoot.ID,
		Branch:    a.defaultRoot.Branch,
		RelPath:   cleaned,
	}, a.defaultRoot, pythonruntime.ErrnoSuccess
}

// hostPathOf is where the path that a program spells lies on the host.
func (a *OverlayAdapter) hostPathOf(raw string) string {
	target, root, errno := a.resolvePath(raw)
	if errno != pythonruntime.ErrnoSuccess {
		return raw
	}
	return root.hostPath(target.RelPath)
}

func cleanConfinedRel(rel string) (string, bool) {
	if rel == "" || rel == "." {
		return "", true
	}
	cleaned := path.Clean(rel)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", false
	}
	return strings.TrimPrefix(cleaned, "/"), true
}

func (a *OverlayAdapter) followSymlinksLocked(ctx context.Context, target pythonruntime.CanonicalTarget, followFinal bool) (pythonruntime.CanonicalTarget, pythonruntime.Errno) {
	if target.Namespace != pythonruntime.NamespaceWorkspace && target.Namespace != pythonruntime.NamespaceScratch {
		return target, pythonruntime.ErrnoSuccess
	}
	cur := target
	for hops := 0; hops < maxSymlinkHops; hops++ {
		if cur.RelPath == "" {
			return cur, pythonruntime.ErrnoSuccess
		}
		parts := strings.Split(cur.RelPath, "/")
		followed := false
		prefix := ""
		for i, part := range parts {
			if prefix == "" {
				prefix = part
			} else {
				prefix += "/" + part
			}
			if i == len(parts)-1 && !followFinal {
				break
			}
			probe := cur
			probe.RelPath = prefix
			linkTarget, isLink, errno := a.readlinkSingleLocked(ctx, probe)
			if errno != pythonruntime.ErrnoSuccess {
				if errno == pythonruntime.ErrnoENOENT {
					return cur, pythonruntime.ErrnoSuccess
				}
				return pythonruntime.CanonicalTarget{}, errno
			}
			if !isLink {
				continue
			}
			if strings.HasPrefix(linkTarget, "/") {
				full := linkTarget
				if i+1 < len(parts) {
					remaining := strings.Join(parts[i+1:], "/")
					full = path.Join(full, remaining)
				}
				nextTarget, _, matched, matchErr := matchAbsoluteGuestPath(a.mountList, a.blockedPaths, a.sharedTempPath, full)
				if !matched {
					return pythonruntime.CanonicalTarget{}, pythonruntime.ErrnoEACCES
				}
				if matchErr != pythonruntime.ErrnoSuccess {
					return pythonruntime.CanonicalTarget{}, matchErr
				}
				cur = nextTarget
				followed = true
				break
			}
			var base string
			parent := path.Dir(prefix)
			if parent == "." {
				base = linkTarget
			} else {
				base = parent + "/" + linkTarget
			}
			if i+1 < len(parts) {
				remaining := strings.Join(parts[i+1:], "/")
				if base == "" {
					base = remaining
				} else {
					base = base + "/" + remaining
				}
			}
			cleaned, ok := cleanConfinedRel(base)
			if !ok {
				return pythonruntime.CanonicalTarget{}, pythonruntime.ErrnoEACCES
			}
			cur.RelPath = cleaned
			// Re-run unified mount selection after every followed relative link
			// so nested read-only outputs, restricted children, blocked paths,
			// or shared temp directories cannot be bypassed via a parent root.
			if fullGuest, hasGuest := a.guestPathForTarget(cur); hasGuest {
				nextTarget, _, matched, matchErr := matchAbsoluteGuestPath(a.mountList, a.blockedPaths, a.sharedTempPath, fullGuest)
				if !matched {
					return pythonruntime.CanonicalTarget{}, pythonruntime.ErrnoEACCES
				}
				if matchErr != pythonruntime.ErrnoSuccess {
					return pythonruntime.CanonicalTarget{}, matchErr
				}
				cur = nextTarget
			}
			followed = true
			break
		}
		if !followed {
			return cur, pythonruntime.ErrnoSuccess
		}
	}
	return pythonruntime.CanonicalTarget{}, pythonruntime.ErrnoEINVAL
}

func (a *OverlayAdapter) readlinkSingleLocked(ctx context.Context, target pythonruntime.CanonicalTarget) (string, bool, pythonruntime.Errno) {
	k := a.canonicalKey(target)
	if target.Namespace == pythonruntime.NamespaceScratch {
		n, ok := a.scratch[k]
		if !ok || n.kind == nodeTombstone {
			return "", false, pythonruntime.ErrnoENOENT
		}
		return n.linkTarget, n.kind == nodeSymlink, pythonruntime.ErrnoSuccess
	}
	if n, ok := a.overlay[k]; ok {
		if n.kind == nodeTombstone {
			return "", false, pythonruntime.ErrnoENOENT
		}
		return n.linkTarget, n.kind == nodeSymlink, pythonruntime.ErrnoSuccess
	}
	if a.store == nil {
		return "", false, pythonruntime.ErrnoENOENT
	}
	snap, errno := a.store.StatDocument(ctx, target)
	if errno != pythonruntime.ErrnoSuccess {
		return "", false, errno
	}
	return snap.LinkTarget, snap.IsSymlink, pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) ensureParentDirLocked(ctx context.Context, target pythonruntime.CanonicalTarget) pythonruntime.Errno {
	if target.RelPath == "" {
		return pythonruntime.ErrnoSuccess
	}
	parent := path.Dir(target.RelPath)
	if parent == "." || parent == "" {
		return pythonruntime.ErrnoSuccess
	}
	pt := target
	pt.RelPath = parent
	info, errno := a.statTargetLocked(ctx, pt)
	if errno != pythonruntime.ErrnoSuccess {
		return errno
	}
	if !info.IsDir {
		return pythonruntime.ErrnoENOTDIR
	}
	return pythonruntime.ErrnoSuccess
}

func (a *OverlayAdapter) statTargetLocked(ctx context.Context, target pythonruntime.CanonicalTarget) (pythonruntime.StatInfo, pythonruntime.Errno) {
	info, _, errno := a.statTargetWithHostLocked(ctx, target)
	return info, errno
}

func (a *OverlayAdapter) statTargetWithHostLocked(ctx context.Context, target pythonruntime.CanonicalTarget) (pythonruntime.StatInfo, bool, pythonruntime.Errno) {
	switch target.Namespace {
	case pythonruntime.NamespaceNullDevice:
		return pythonruntime.StatInfo{
			Target:  target,
			Name:    "null",
			Mode:    fs.ModeDevice | fs.ModeCharDevice | 0o666,
			ModTime: a.now().UTC(),
		}, false, pythonruntime.ErrnoSuccess
	case pythonruntime.NamespaceRuntime, pythonruntime.NamespacePackages:
		if data, ok := a.roFiles[CanonicalKeyOf(target)]; ok {
			return pythonruntime.StatInfo{
				Target:  target,
				Name:    path.Base(target.RelPath),
				Size:    int64(len(data)),
				Mode:    0o444,
				ModTime: a.now().UTC(),
			}, false, pythonruntime.ErrnoSuccess
		}
		if target.RelPath == "" {
			return pythonruntime.StatInfo{
				Target:  target,
				Name:    string(target.Namespace),
				Mode:    fs.ModeDir | 0o555,
				ModTime: a.now().UTC(),
				IsDir:   true,
			}, false, pythonruntime.ErrnoSuccess
		}
		return pythonruntime.StatInfo{}, false, pythonruntime.ErrnoENOENT
	case pythonruntime.NamespaceScratch:
		if target.RelPath == "" {
			return pythonruntime.StatInfo{
				Target:  target,
				Name:    "scratch",
				Mode:    fs.ModeDir | 0o755,
				ModTime: a.now().UTC(),
				IsDir:   true,
				Inode:   2,
			}, false, pythonruntime.ErrnoSuccess
		}
		n, ok := a.scratch[CanonicalKeyOf(target)]
		if !ok || n.kind == nodeTombstone {
			return pythonruntime.StatInfo{}, false, pythonruntime.ErrnoENOENT
		}
		return nodeStatInfo(n), false, pythonruntime.ErrnoSuccess
	case pythonruntime.NamespaceWorkspace:
	}

	if target.RelPath == "" {
		if a.store != nil {
			snap, errno := a.store.StatDocument(ctx, target)
			if errno != pythonruntime.ErrnoSuccess {
				return pythonruntime.StatInfo{}, false, errno
			}
			return applyOverlayDirModTime(snapshotStatInfo(snap), a.dirModTime, a.canonicalKey(target)), true, pythonruntime.ErrnoSuccess
		}
		return pythonruntime.StatInfo{
			Target:  target,
			Name:    target.RootID,
			Mode:    fs.ModeDir | 0o755,
			ModTime: a.now().UTC(),
			IsDir:   true,
			Inode:   1,
		}, false, pythonruntime.ErrnoSuccess
	}
	k := a.canonicalKey(target)
	if n, ok := a.overlay[k]; ok {
		if n.kind == nodeTombstone {
			return pythonruntime.StatInfo{}, false, pythonruntime.ErrnoENOENT
		}
		return applyOverlayDirModTime(nodeStatInfo(n), a.dirModTime, k), false, pythonruntime.ErrnoSuccess
	}
	if a.store == nil {
		return pythonruntime.StatInfo{}, false, pythonruntime.ErrnoENOENT
	}
	snap, errno := a.store.StatDocument(ctx, target)
	if errno != pythonruntime.ErrnoSuccess {
		return pythonruntime.StatInfo{}, false, errno
	}
	return applyOverlayDirModTime(snapshotStatInfo(snap), a.dirModTime, k), true, pythonruntime.ErrnoSuccess
}

func parentTarget(target pythonruntime.CanonicalTarget) pythonruntime.CanonicalTarget {
	parentRel := path.Dir(cleanRelPath(target.RelPath))
	if parentRel == "." {
		parentRel = ""
	}
	parent := target
	parent.RelPath = parentRel
	parent.DocumentID = ""
	parent.EntryID = ""
	return parent
}

func touchOverlayParentDir(ctx context.Context, a *OverlayAdapter, target pythonruntime.CanonicalTarget, now time.Time) {
	if target.Namespace != pythonruntime.NamespaceWorkspace || target.RelPath == "" {
		return
	}
	parent := parentTarget(target)
	pk := a.canonicalKey(parent)
	effective := a.dirModTime[pk]
	if n, ok := a.overlay[pk]; ok && n.kind == nodeDir {
		n.mu.Lock()
		if n.modTime.After(effective) {
			effective = n.modTime
		}
		n.mu.Unlock()
	}
	if n, ok := a.readObjects[pk]; ok && n.kind == nodeDir && !n.unlinked {
		n.mu.Lock()
		if n.modTime.After(effective) {
			effective = n.modTime
		}
		n.mu.Unlock()
	}
	if effective.IsZero() && a.store != nil {
		if snap, errno := a.store.StatDocument(ctx, parent); errno == pythonruntime.ErrnoSuccess {
			effective = snap.ModTime
		}
	}
	next := now
	if !effective.IsZero() && next.Sub(effective) < time.Millisecond {
		next = effective.Add(time.Millisecond)
	}
	a.dirModTime[pk] = next
	if n, ok := a.overlay[pk]; ok && n.kind == nodeDir {
		n.mu.Lock()
		n.modTime = next
		n.mu.Unlock()
	}
	if n, ok := a.readObjects[pk]; ok && n.kind == nodeDir && !n.unlinked {
		n.mu.Lock()
		n.modTime = next
		n.mu.Unlock()
	}
}

func applyOverlayDirModTime(info pythonruntime.StatInfo, dirModTime map[CanonicalKey]time.Time, key CanonicalKey) pythonruntime.StatInfo {
	if !info.IsDir {
		return info
	}
	if mt, ok := dirModTime[key]; ok {
		info.ModTime = mt
	}
	return info
}

func hydrateOverlayDirModTime(dirModTime map[CanonicalKey]time.Time, key CanonicalKey, node *overlayNode) {
	if node.kind == nodeDir {
		if mt, ok := dirModTime[key]; ok {
			node.modTime = mt
		}
	}
}

func moveOverlayDirModTime(dirModTime map[CanonicalKey]time.Time, oldKey, newKey CanonicalKey) {
	delete(dirModTime, newKey)
	if mt, ok := dirModTime[oldKey]; ok {
		delete(dirModTime, oldKey)
		dirModTime[newKey] = mt
	}
}

func nodeStatInfo(n *overlayNode) pythonruntime.StatInfo {
	n.mu.Lock()
	defer n.mu.Unlock()
	return nodeStatInfoLocked(n)
}

func nodeStatInfoLocked(n *overlayNode) pythonruntime.StatInfo {
	name := path.Base(n.target.RelPath)
	if n.target.RelPath == "" {
		name = n.target.RootID
	}
	at := n.accessTime
	if at.IsZero() {
		at = n.modTime
	}
	return pythonruntime.StatInfo{
		Target:     n.target,
		Name:       name,
		Size:       n.size(),
		Mode:       n.mode,
		AccessTime: at,
		ModTime:    n.modTime,
		IsDir:      n.kind == nodeDir,
		IsSymlink:  n.kind == nodeSymlink,
		Dev:        n.dev,
		Inode:      n.inode,
	}
}

func snapshotStatInfo(snap DocumentSnapshot) pythonruntime.StatInfo {
	name := path.Base(snap.Target.RelPath)
	if snap.Target.RelPath == "" {
		name = snap.Target.RootID
	}
	at := snap.AccessTime
	if at.IsZero() {
		at = snap.ModTime
	}
	return pythonruntime.StatInfo{
		Target:     snap.Target,
		Name:       name,
		Size:       snap.Size,
		Mode:       snap.Mode,
		AccessTime: at,
		ModTime:    snap.ModTime,
		IsDir:      snap.IsDir,
		IsSymlink:  snap.IsSymlink,
		Dev:        snap.Dev,
		Inode:      snap.Inode,
	}
}
