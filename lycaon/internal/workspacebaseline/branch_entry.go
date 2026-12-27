package workspacebaseline

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// A file or link replacing a folder takes the old descendants out of the
// worker tree. A link at the final name is itself the worker's change.
type branchEntry struct {
	parent *os.Root
	name   string
	info   os.FileInfo
}

// A manifest visits names in order. Keep only their common parent
// chain, releasing a directory as soon as the walk leaves it.
type branchTree struct {
	branch     string
	chain      []*os.Root
	components []string
}

func (t *branchTree) close() {
	for _, dir := range t.chain {
		_ = dir.Close()
	}
	t.chain = nil
	t.components = nil
}

func (t *branchTree) parent(rel string, create bool) (*os.Root, error) {
	if rel == "." || !filepath.IsLocal(rel) || filepath.Clean(rel) != rel {
		return nil, os.ErrInvalid
	}
	if len(t.chain) == 0 {
		root, err := os.OpenRoot(t.branch)
		if err != nil {
			return nil, err
		}
		t.chain = append(t.chain, root)
	}
	var parts []string
	if dir := filepath.Dir(rel); dir != "." {
		parts = strings.Split(dir, string(filepath.Separator))
	}
	shared := 0
	for shared < len(parts) && shared < len(t.components) && parts[shared] == t.components[shared] {
		shared++
	}
	for _, dir := range t.chain[shared+1:] {
		_ = dir.Close()
	}
	t.chain = t.chain[:shared+1]
	t.components = t.components[:shared]
	dir := t.chain[shared]
	for _, part := range parts[shared:] {
		info, err := dir.Lstat(part)
		if errors.Is(err, os.ErrNotExist) {
			if !create {
				return nil, nil
			}
			if err := dir.Mkdir(part, 0750); err != nil {
				return nil, err
			}
		} else if err != nil {
			return nil, err
		} else if !info.IsDir() {
			if create {
				return nil, os.ErrInvalid
			}
			return nil, nil
		}
		child, err := workerplacement.OpenDirectory(dir, part)
		if err != nil {
			return nil, err
		}
		t.chain = append(t.chain, child)
		t.components = append(t.components, part)
		dir = child
	}
	return dir, nil
}

func (t *branchTree) lookup(abs string) (branchEntry, error) {
	rel, err := filepath.Rel(t.branch, abs)
	if err != nil {
		return branchEntry{}, err
	}
	parent, err := t.parent(rel, false)
	if err != nil || parent == nil {
		return branchEntry{}, err
	}
	name := filepath.Base(rel)
	info, err := parent.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return branchEntry{}, nil
	}
	if err != nil {
		return branchEntry{}, err
	}
	return branchEntry{parent, name, info}, nil
}

func (e branchEntry) open() (*os.File, error) {
	if e.info == nil || !e.info.Mode().IsRegular() {
		return nil, os.ErrInvalid
	}
	f, err := fseffect.OpenReadChild(e.parent, e.name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || !os.SameFile(e.info, info)) {
		err = fseffect.ErrPredicateChanged
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

// BranchEntryInfo returns nil for a name outside the current branch tree.
func BranchEntryInfo(branch, abs string) (os.FileInfo, error) {
	tree := branchTree{branch: branch}
	defer tree.close()
	entry, err := tree.lookup(abs)
	return entry.info, err
}
