package workspacebaseline

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

// A file or link replacing a folder takes the old descendants out of the
// worker tree. A link at the final name is itself the worker's change.
type branchEntry struct {
	parent *os.Root
	name   string
	info   os.FileInfo
}

type branchTree struct {
	branch  string
	parents fspath.ParentChain
}

func (t *branchTree) close() {
	t.parents.Close()
	if t.parents.Root != nil {
		_ = t.parents.Root.Close()
	}
}

func (t *branchTree) lookup(abs string) (branchEntry, error) {
	rel, err := filepath.Rel(t.branch, abs)
	if err != nil {
		return branchEntry{}, err
	}
	if t.parents.Root == nil {
		t.parents.Root, err = os.OpenRoot(t.branch)
		if err != nil {
			return branchEntry{}, err
		}
	}
	parent, err := t.parents.Parent(rel, false)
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
