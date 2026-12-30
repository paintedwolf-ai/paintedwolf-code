package workerplacement

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
)

// StoredBytes counts the contents of reachable folders, excluding names
// that belong to a branch on another disk.
func (v *Volumes) StoredBytes(ctx context.Context) (int64, error) {
	var total int64
	for id, base := range v.Roots {
		size, err := directorySize(ctx, base, func(rel string) bool {
			key, name, found := strings.Cut(rel, "/")
			if !found || strings.Contains(name, "/") {
				return true
			}
			owner := v.Branches[BranchKey(key, strings.TrimSuffix(name, enginepaths.JobMetaDirSuffix))]
			return owner == "" || owner == id
		})
		if err != nil {
			return 0, err
		}
		total += size
	}
	return total, nil
}

// TreeBytes measures only a registered worker's tree, excluding its metadata.
func (v *Volumes) TreeBytes(ctx context.Context, branch PlacedBranch) (int64, error) {
	base := v.Roots[branch.Folder.ID]
	if base == nil || v.Branches[BranchKey(branch.ProjectKey, branch.JobID)] != branch.Folder.ID {
		return 0, nil
	}
	project, err := fspath.OpenDirectory(base, branch.ProjectKey, nil)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = project.Close() }()
	tree, err := fspath.OpenDirectory(project, branch.JobID, nil)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = tree.Close() }()
	return directorySize(ctx, tree, nil)
}

func directorySize(ctx context.Context, root *os.Root, include func(string) bool) (int64, error) {
	var total int64
	err := fs.WalkDir(root.FS(), ".", func(rel string, entry fs.DirEntry, err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if include != nil && !include(rel) {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := entry.Info()
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err == nil {
			total += info.Size()
		}
		return err
	})
	return total, err
}
