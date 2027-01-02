package layeredfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// WorkingChanges is what a disconnected view's working storage says it changed.
type WorkingChanges struct {
	Changes []ChangeEntry
	// Touched names every path the storage has a record of, including names later removed.
	Touched []QualifiedPath
	// Specials names the pipes and sockets the view holds. Changes omits them, or shows what one
	// replaced as deleted.
	Specials []QualifiedPath
}

// ReadWorkingChanges reads a disconnected view without resuming it. A torn
// tail can be repaired for continued use, but cannot prove it safe to discard.
// On error Touched may be incomplete and cannot authorize removal.
func ReadWorkingChanges(root string) (WorkingChanges, error) {
	b, err := openBackingDirectories(filepath.Join(root, "working"), filepath.Join(root, "bases"), filepath.Join(root, "journal"))
	if err != nil {
		return WorkingChanges{}, err
	}
	defer b.close()
	for name, dir := range map[string]*os.File{"working": b.workDirFile, "bases": b.baseDirFile, "journal": b.journalDirFile} {
		held, err := dir.Stat()
		if err != nil {
			return WorkingChanges{}, err
		}
		entry, err := os.Lstat(filepath.Join(root, name))
		if err != nil || !entry.IsDir() || !os.SameFile(entry, held) {
			return WorkingChanges{}, errors.Join(ErrWorkingStateUnusable, err)
		}
	}
	storage := workingStorage{backing: b, state: newViewState(nil), wal: &workingLog{}}
	snapshot, log, readErr := b.workingRecords()
	touched := make(workingPaths)
	report, err := storage.replay(snapshot, log, touched)
	paths := make([]QualifiedPath, 0, len(touched))
	for path := range touched {
		paths = append(paths, path)
	}
	sortPaths(paths)
	if readErr != nil || err != nil || report.TruncatedBytes != 0 {
		if len(paths) == 0 {
			paths = nil
		}
		return WorkingChanges{Touched: paths}, errors.Join(ErrWorkingStateUnusable, readErr, err)
	}
	if err := storage.checkFiles(); err != nil {
		return WorkingChanges{Touched: paths}, err
	}
	var specials []QualifiedPath
	for path, id := range storage.state.pathIndex {
		if storage.state.nodesByID[id].kind.IsSpecial() && !IsGitMetadataPath(path.Rel) {
			specials = append(specials, path)
		}
	}
	sortPaths(specials)
	c := &Core{backing: b, state: storage.state, wal: storage.wal}
	changes, err := c.EnumerateChanges(true)
	if err != nil {
		return WorkingChanges{}, err
	}
	return WorkingChanges{Changes: changes, Touched: paths, Specials: specials}, nil
}

// Track the names in the exact records replayed, including names later removed.
type workingPaths map[QualifiedPath]struct{}

func (seen workingPaths) add(paths []workingPath, nodes []workingNode) {
	if seen == nil {
		return
	}
	for _, p := range paths {
		seen[p.Path] = struct{}{}
	}
	for _, node := range nodes {
		for _, path := range node.Paths {
			seen[path] = struct{}{}
		}
	}
}

func (w workingStorage) checkFiles() error {
	entries, err := w.backing.workDirFile.ReadDir(-1)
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
	for path, id := range w.state.pathIndex {
		node := w.state.nodesByID[id]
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
		node.flags.backingPath = filepath.Join(w.backing.workDir, name)
		node.size = info.Size()
	}
	for _, node := range w.state.nodesByID {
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
