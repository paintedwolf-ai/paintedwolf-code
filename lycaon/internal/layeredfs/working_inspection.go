package layeredfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ReadWorkingChanges reads a disconnected view without resuming it. A torn
// tail can be repaired for continued use, but cannot prove it safe to discard.
func ReadWorkingChanges(root string) ([]ChangeEntry, error) {
	b, err := openBackingDirectories(filepath.Join(root, "working"), filepath.Join(root, "bases"), filepath.Join(root, "journal"))
	if err != nil {
		return nil, err
	}
	defer b.close()
	for name, dir := range map[string]*os.File{"working": b.workDirFile, "bases": b.baseDirFile, "journal": b.journalDirFile} {
		held, err := dir.Stat()
		if err != nil {
			return nil, err
		}
		entry, err := os.Lstat(filepath.Join(root, name))
		if err != nil || !entry.IsDir() || !os.SameFile(entry, held) {
			return nil, errors.Join(ErrWorkingStateUnusable, err)
		}
	}
	c := &Core{backing: b, state: newViewState(nil), wal: &workingLog{}}
	snapshot, log, err := b.workingRecords()
	if err != nil {
		return nil, err
	}
	report, err := c.replayWorkingState(snapshot, log)
	if err != nil || report.TruncatedBytes != 0 {
		return nil, errors.Join(ErrWorkingStateUnusable, err)
	}
	if err := c.checkWorkingFiles(); err != nil {
		return nil, err
	}
	return c.EnumerateChanges(true)
}

func (c *Core) checkWorkingFiles() error {
	entries, err := c.backing.workDirFile.ReadDir(-1)
	if err != nil {
		return err
	}
	files := make(map[string]os.FileInfo, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: unexpected working entry %q", ErrWorkingStateUnusable, entry.Name())
		}
		files[entry.Name()] = info
	}
	seen := make(map[NodeID]bool)
	for path, id := range c.state.pathIndex {
		node := c.state.nodesByID[id]
		if node == nil || node.flags.unlinked {
			return fmt.Errorf("%w: missing node for %s", ErrWorkingStateUnusable, path.Rel)
		}
		if _, ok := node.paths[path]; !ok {
			return fmt.Errorf("%w: inconsistent path %s", ErrWorkingStateUnusable, path.Rel)
		}
		if node.flags.gitHostPath != "" {
			if node.flags.backingName != "" || !IsGitMetadataPath(path.Rel) {
				return ErrWorkingStateUnusable
			}
			continue
		}
		if seen[id] || node.kind != EntryRegular {
			continue
		}
		seen[id] = true
		name := node.flags.backingName
		info, ok := files[name]
		if !ok {
			return fmt.Errorf("%w: missing working file %q", ErrWorkingStateUnusable, name)
		}
		delete(files, name)
		node.flags.backingPath = filepath.Join(c.backing.workDir, name)
		node.size = info.Size()
	}
	for _, node := range c.state.nodesByID {
		if node.heldUnlink() {
			delete(files, node.flags.backingName)
		}
	}
	for name := range files {
		return fmt.Errorf("%w: unrecorded working file %q", ErrWorkingStateUnusable, name)
	}
	return nil
}

func (n *privateNode) heldUnlink() bool {
	return n.flags.unlinked && len(n.paths) == 0 && n.kind == EntryRegular &&
		n.flags.backingName != "" && n.flags.gitHostPath == ""
}
