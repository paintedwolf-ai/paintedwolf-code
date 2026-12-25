package projectcontrib

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/governance"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// guidanceIndex holds the AGENTS.md paths under one root with evidence of the
// folders that named them. It covers the folders governance.ListIndex covers.
type guidanceIndex struct {
	evidence repochange.Evidence
	files    map[string]struct{}
	list     func(*os.File) ([]fs.DirEntry, error)
}

func listFolder(folder *os.File) ([]fs.DirEntry, error) { return folder.ReadDir(-1) }

// refresh makes the index current as of the call. It lists only folders that
// changed or were never listed. After an error the index is empty, so that a
// partly read folder cannot pass for a complete one.
func (x *guidanceIndex) refresh(ctx context.Context, root string) (err error) {
	defer func() {
		if err != nil {
			x.evidence.Reset()
			x.files = nil
		}
	}()
	if x.files == nil {
		x.files = make(map[string]struct{})
		return x.readFolder(ctx, root, ".")
	}
	changed, err := x.evidence.Confirm(ctx, root)
	if err != nil {
		return err
	}
	for _, rel := range changed {
		// Reading a parent may already have dropped this folder.
		if x.evidence.HasFolder(rel) {
			if err := x.readFolder(ctx, root, rel); err != nil {
				return err
			}
		}
	}
	return nil
}

func (x *guidanceIndex) readFolder(ctx context.Context, root, rel string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entries, err := x.listEntries(root, rel)
	if rel != "." && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)) {
		x.evidence.Forget(rel)
		x.dropFiles(func(file string) bool { return repochange.ChildBeneath(rel, file) != "" })
		return nil
	}
	if err != nil {
		return err
	}
	keptDirs := make(map[string]bool)
	keptFiles := make(map[string]bool)
	var folders []string
	for _, entry := range entries {
		child := path.Join(rel, entry.Name())
		switch {
		case entry.IsDir() && !omitsGuidance(child, entry.Name()):
			keptDirs[child] = true
			folders = append(folders, child)
		case entry.Type().IsRegular() && entry.Name() == protectedpath.AgentsMDFileName:
			keptFiles[child] = true
			x.files[child] = struct{}{}
		}
	}
	x.evidence.KeepChildren(rel, func(child string) bool { return keptDirs[child] })
	x.dropFiles(func(file string) bool {
		child := repochange.ChildBeneath(rel, file)
		return child != "" && !((file == child && keptFiles[child]) || (file != child && keptDirs[child]))
	})
	for _, child := range folders {
		if !x.evidence.HasFolder(child) {
			if err := x.readFolder(ctx, root, child); err != nil {
				return err
			}
		}
	}
	return nil
}

func (x *guidanceIndex) listEntries(root, rel string) ([]fs.DirEntry, error) {
	full := filepath.Join(root, filepath.FromSlash(rel))
	// Discovery does not follow links, and Confirm compares the entry itself.
	if info, err := os.Lstat(full); err != nil {
		return nil, err
	} else if !info.IsDir() {
		return nil, &fs.PathError{Op: "list", Path: full, Err: syscall.ENOTDIR}
	}
	folder, err := os.OpenFile(full, fspath.DirectoryOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = folder.Close() }()
	if err := x.evidence.ReadFolder(rel, folder); err != nil {
		return nil, err
	}
	return x.list(folder)
}

func (x *guidanceIndex) dropFiles(drop func(string) bool) {
	maps.DeleteFunc(x.files, func(file string, _ struct{}) bool { return drop(file) })
}

func (x *guidanceIndex) resolved() []governance.ResolvedAgentsMD {
	out := make([]governance.ResolvedAgentsMD, 0, len(x.files))
	for _, file := range slices.Sorted(maps.Keys(x.files)) {
		out = append(out, governance.ResolvedAgentsMD{Path: file})
	}
	return out
}

func omitsGuidance(rel, name string) bool {
	return sandbox.ShouldSkipDir(rel, name) || sandbox.IsHiddenName(name) || governance.ListIndexOmitDir(name)
}
