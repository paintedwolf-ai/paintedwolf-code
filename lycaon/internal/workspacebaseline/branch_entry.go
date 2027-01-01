package workspacebaseline

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/textfile"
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
	return fseffect.OpenRegularChild(e.parent, e.name, e.info)
}

// BranchEntryInfo returns nil for a name outside the current branch tree.
func BranchEntryInfo(branch, abs string) (os.FileInfo, error) {
	tree := branchTree{branch: branch}
	defer tree.close()
	entry, err := tree.lookup(abs)
	return entry.info, err
}

// Live is a file as it stands in a folder now.
type Live struct {
	// Present is false when nothing is at the path.
	Present bool
	// HasText is false for a file whose text cannot be compared: binary, special
	// or larger than MaxContentBytes.
	HasText bool
	Text    string
}

// LiveInFolder reads a file below folder without leaving it through a link.
func LiveInFolder(folder, rel string) (Live, error) {
	if rel == "" || filepath.IsAbs(rel) || sandbox.HasParentTraversal(rel) {
		return Live{}, fmt.Errorf("invalid path %q", rel)
	}
	tree := branchTree{branch: folder}
	defer tree.close()
	current, err := tree.lookup(filepath.Join(folder, filepath.FromSlash(rel)))
	if err != nil || current.info == nil {
		return Live{}, err
	}
	out := Live{Present: true}
	out.Text, out.HasText = liveText(current, "")
	return out, nil
}

// LiveInBranch reads the file that a manifest path names in a branch.
func LiveInBranch(roots []projectroot.RootRef, branch, path string) (Live, error) {
	base, rel, err := branchLocation(roots, branch, path)
	if err != nil {
		return Live{}, err
	}
	return LiveInFolder(base, rel)
}

// ComparableText is content in the form that Live has it.
func ComparableText(content string) (string, bool) {
	text, _, err := textfile.Decode([]byte(content), textfile.LimitsForRaw(MaxContentBytes))
	return text, err == nil
}
