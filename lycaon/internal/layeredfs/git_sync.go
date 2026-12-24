package layeredfs

import (
	"github.com/lycaon/lycaon/internal/fspath"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type gitOverlayItem struct {
	qp   QualifiedPath
	node *privateNode
}

func resolveMutableGitTarget(c *Core, qpath QualifiedPath) (hostPath string, isRepoRoot bool, ok bool, err error) {
	if c == nil {
		return "", false, false, nil
	}
	rootID := qpath.RootID
	if rootID == "" {
		rootID = c.roots.activeRootID
	}
	prov, exists := c.roots.providers[rootID]
	if !exists || prov == nil {
		return "", false, false, nil
	}
	mgp, isMutable := prov.(MutableGitProvider)
	if !isMutable {
		return "", false, false, nil
	}
	return mgp.ResolveMutableGitTarget(qpath.Rel)
}

// acrossGitStorage reports whether exactly one of two paths lies in a private repository. The two
// sides keep their bytes in different places, so like two devices they share no file.
func acrossGitStorage(c *Core, a, b QualifiedPath) (bool, error) {
	_, _, aGit, err := resolveMutableGitTarget(c, a)
	if err != nil {
		return false, err
	}
	_, _, bGit, err := resolveMutableGitTarget(c, b)
	return aGit != bGit, err
}

// refreshMutableGitNodeLocked refreshes or retires a privateNode backed directly by privateGitDir
// so mutations made directly in privateGitDir (e.g. by GitExecutor) are immediately coherent through Core.
func refreshMutableGitNodeLocked(c *Core, qpath QualifiedPath, node *privateNode) bool {
	if node == nil || node.flags.gitHostPath == "" {
		return true
	}
	info, err := os.Lstat(node.flags.gitHostPath)
	if err != nil {
		if os.IsNotExist(err) && !hasOpenHandlesForNodeLocked(c, node.id) {
			c.state.dropPrivatePath(qpath)
			c.state.unmarkDeleted(qpath)
			delete(c.state.transient, qpath)
			delete(node.paths, qpath)
			if len(node.paths) == 0 {
				node.flags.unlinked = true
				reclaimNodeLocked(c, node)
			}
			return false
		}
		return true
	}
	if !hasOpenHandlesForNodeLocked(c, node.id) {
		node.size = info.Size()
		node.mode = info.Mode()
		node.mtime = info.ModTime()
		node.ctime = info.ModTime()
		if info.Mode()&fs.ModeSymlink != 0 {
			if target, lErr := os.Readlink(node.flags.gitHostPath); lErr == nil {
				node.flags.linkTarget = target
				node.size = int64(len(target))
			}
		}
	}
	return true
}

// rehomeGitHostNodeLocked keeps a file with several names reachable once the host name gone, through
// which the node reached it, is removed or names another file.
func rehomeGitHostNodeLocked(c *Core, node *privateNode, gone string) {
	if node.flags.gitHostPath == "" || node.flags.gitHostPath != gone {
		return
	}
	for qpath := range node.paths {
		hostPath, isRepoRoot, isMutable, err := resolveMutableGitTarget(c, qpath)
		if err != nil || !isMutable || isRepoRoot {
			continue
		}
		node.flags.gitHostPath = hostPath
		if node.kind == EntryRegular {
			delete(c.state.dirtyBackingFiles, node.flags.backingPath)
			node.flags.backingPath = hostPath
			markDirtyBackingFileLocked(c, hostPath)
		}
		c.state.noteNode(node.id)
		return
	}
}

func matchRepoGitMetadataRel(rel, repoRel string) (subRel string, isRepoRoot, ok bool) {
	rel = cleanRelPath(rel)
	repoRel = cleanRelPath(repoRel)
	gitPrefix := ".git"
	if repoRel != "" && repoRel != "." {
		gitPrefix = repoRel + "/.git"
	}
	if rel == gitPrefix {
		return ".", true, true
	}
	if strings.HasPrefix(rel, gitPrefix+"/") {
		return strings.TrimPrefix(rel, gitPrefix+"/"), false, true
	}
	return "", false, false
}

// SyncGitOverlayTo flushes and materializes any private upper-layer `.git` mutations
// under (rootID, repoRel) into privGitDir, removing them from Core's private overlay so
// privGitDir remains the single authority for private Git state.
func (c *Core) SyncGitOverlayTo(rootID, repoRel, privGitDir string) error {
	if c == nil || privGitDir == "" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state.released {
		return nil
	}
	if rootID == "" {
		rootID = c.roots.activeRootID
	}

	for _, h := range c.state.handles {
		if h == nil || h.closed || h.file == nil {
			continue
		}
		if _, _, ok := matchRepoGitMetadataRel(h.qpath.Rel, repoRel); h.qpath.RootID == rootID && ok {
			_ = syncFD(int(h.file.Fd()))
		}
	}

	for qp := range c.state.deletedPaths {
		subRel, isRepoRoot, ok := matchRepoGitMetadataRel(qp.Rel, repoRel)
		if qp.RootID != rootID || !ok {
			continue
		}
		if !isRepoRoot {
			_ = os.RemoveAll(filepath.Join(privGitDir, filepath.FromSlash(subRel)))
		}
		c.state.unmarkDeleted(qp)
		delete(c.state.transient, qp)
		if base, ok := c.state.basesByPath[qp]; ok {
			if base.BackingFile != "" && c.backing.baseDirFile != nil {
				_ = unlinkBackingFile(int(c.backing.baseDirFile.Fd()), filepath.Base(base.BackingFile))
				delete(c.state.dirtyBackingFiles, base.BackingFile)
			}
			c.state.dropBase(qp)
		}
	}

	var items []gitOverlayItem
	for qp, nid := range c.state.pathIndex {
		if _, _, ok := matchRepoGitMetadataRel(qp.Rel, repoRel); qp.RootID != rootID || !ok {
			continue
		}
		items = append(items, gitOverlayItem{
			qp:   qp,
			node: c.state.nodesByID[nid],
		})
	}
	sort.Slice(items, func(i, j int) bool {
		if len(items[i].qp.Rel) != len(items[j].qp.Rel) {
			return len(items[i].qp.Rel) < len(items[j].qp.Rel)
		}
		return items[i].qp.Rel < items[j].qp.Rel
	})

	for _, item := range items {
		qp := item.qp
		node := item.node
		if node == nil {
			c.state.dropPrivatePath(qp)
			continue
		}
		subRel, isRepoRoot, _ := matchRepoGitMetadataRel(qp.Rel, repoRel)
		if isRepoRoot {
			c.state.dropPrivatePath(qp)
			delete(c.state.transient, qp)
			if base, ok := c.state.basesByPath[qp]; ok {
				if base.BackingFile != "" && c.backing.baseDirFile != nil {
					_ = unlinkBackingFile(int(c.backing.baseDirFile.Fd()), filepath.Base(base.BackingFile))
					delete(c.state.dirtyBackingFiles, base.BackingFile)
				}
				c.state.dropBase(qp)
			}
			delete(node.paths, qp)
			if len(node.paths) == 0 {
				node.flags.unlinked = true
				reclaimNodeLocked(c, node)
			}
			continue
		}

		target := filepath.Join(privGitDir, filepath.FromSlash(subRel))
		switch node.kind {
		case EntryDirectory:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case EntrySymlink:
			_ = os.RemoveAll(target)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(node.flags.linkTarget, target); err != nil {
				return err
			}
		default:
			// A file already kept in the repository is there under each of its names.
			if node.flags.backingPath != "" && node.flags.gitHostPath == "" {
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					return err
				}
				perm := node.mode.Perm()
				if perm == 0 {
					perm = 0o644
				}
				if err := copyGitOverlayFile(node.flags.backingPath, target, perm); err != nil {
					return err
				}
			}
		}

		keepIdentityLocked(c, node, qp, target)
		c.state.dropPrivatePath(qp)
		delete(c.state.transient, qp)
		if base, ok := c.state.basesByPath[qp]; ok {
			if base.BackingFile != "" && c.backing.baseDirFile != nil {
				_ = unlinkBackingFile(int(c.backing.baseDirFile.Fd()), filepath.Base(base.BackingFile))
				delete(c.state.dirtyBackingFiles, base.BackingFile)
			}
			c.state.dropBase(qp)
		}
		delete(node.paths, qp)
		if len(node.paths) == 0 {
			node.flags.unlinked = true
			if !hasOpenHandlesForNodeLocked(c, node.id) {
				if node.flags.backingName != "" && c.backing.workDirFile != nil {
					_ = unlinkBackingFile(int(c.backing.workDirFile.Fd()), node.flags.backingName)
				} else if node.flags.backingPath != "" && node.flags.gitHostPath == "" && filepath.Clean(node.flags.backingPath) != filepath.Clean(target) {
					_ = os.Remove(node.flags.backingPath)
				}
				if node.flags.backingPath != "" {
					delete(c.state.dirtyBackingFiles, node.flags.backingPath)
				}
				reclaimNodeLocked(c, node)
			}
		}
	}
	return nil
}

func copyGitOverlayFile(src, dst string, perm fs.FileMode) error {
	if filepath.Clean(src) == filepath.Clean(dst) {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()

	_ = os.RemoveAll(dst)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, perm)
}

func fileInfoIno(info fs.FileInfo) uint64 {
	if info == nil {
		return 0
	}
	return fspath.ObserveFile(info).Identity.Inode
}
