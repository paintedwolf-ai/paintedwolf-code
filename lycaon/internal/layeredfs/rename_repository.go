package layeredfs

import (
	"io/fs"
	"os"
	"path"
	"syscall"
)

// takenOver is a repository file that got a name in the view's own storage.
type takenOver struct {
	node       *privateNode
	info       fs.FileInfo
	name, path string
}

// takeOverRepositoriesLocked gives every file of a repository below a renamed folder a name in the
// view's own storage. Private repository storage belongs to the repository's old path and is cleared
// after the rename. If one file cannot be taken over, nothing changes. Storage that cannot share a file
// is another device, so the caller has to copy.
func takeOverRepositoriesLocked(c *Core, moved []QualifiedPath, movedTo func(QualifiedPath) QualifiedPath) (err error) {
	var taken []takenOver
	defer func() {
		if err == nil {
			return
		}
		for _, t := range taken {
			if t.name != "" {
				_ = os.Remove(t.path)
			}
		}
	}()
	seen := map[NodeID]bool{}
	for _, qpath := range moved {
		if path.Base(qpath.Rel) == ".git" {
			_, _, inUse, err := resolveMutableGitTarget(c, movedTo(qpath))
			if err != nil {
				return err
			}
			if inUse {
				return syscall.EXDEV
			}
		}
		node := c.state.nodesByID[c.state.pathIndex[qpath]]
		if node == nil || node.flags.gitHostPath == "" || seen[node.id] {
			continue
		}
		seen[node.id] = true
		info, err := os.Lstat(node.flags.gitHostPath)
		if err != nil {
			return err
		}
		t := takenOver{node: node, info: info}
		if node.kind == EntryRegular {
			t.name, t.path = c.state.allocStorageFile(c.backing.workDir, "work")
			if err := os.Link(node.flags.gitHostPath, t.path); err != nil {
				return syscall.EXDEV
			}
		}
		taken = append(taken, t)
	}
	for _, t := range taken {
		flags := &t.node.flags
		delete(c.state.dirtyBackingFiles, flags.backingPath)
		flags.gitHostPath, flags.gitHostFile, flags.backingName, flags.backingPath = "", nil, t.name, t.path
		t.node.mode, t.node.mtime = t.info.Mode(), t.info.ModTime()
		if t.name != "" {
			t.node.size, flags.contentChanged = t.info.Size(), true
			_ = os.Chmod(t.path, 0o600)
			markDirtyBackingFileLocked(c, t.path)
		}
	}
	return nil
}
