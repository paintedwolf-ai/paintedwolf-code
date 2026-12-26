package project

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// FolderInUse answers whether somebody works in the folder at a path: a project
// that has it as a root or as a root's place in an active worktree, or a worker
// whose copy it is. An error means that this is not known.
func FolderInUse(database db.Handle, projects ProjectLister) func(ctx context.Context, path string) (bool, error) {
	return func(ctx context.Context, path string) (bool, error) {
		list, err := projects.List(ctx)
		if err != nil {
			return false, err
		}
		if HasPath(list, path) {
			return true, nil
		}
		if enginepaths.IsWorkerBranchPath(path) {
			_, err := os.Lstat(path)
			if err == nil {
				return true, nil
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return false, fmt.Errorf("look for worker folder: %w", err)
			}
		}
		active, err := db.New(database).ListActiveSourceWorktreeFolders(ctx)
		if err != nil {
			return false, fmt.Errorf("list worktrees: %w", err)
		}
		return HasFolder(withWorktreeRoots(list, active), path)
	}
}

// withWorktreeRoots adds to each project the places of its roots in its worktrees.
func withWorktreeRoots(projects []Project, active []db.ListActiveSourceWorktreeFoldersRow) []Project {
	out := slices.Clone(projects)
	for i := range out {
		stored := out[i].Roots
		roots := slices.Clone(stored)
		for _, worktree := range active {
			if worktree.ProjectID != out[i].ID {
				continue
			}
			for _, root := range stored {
				if place, ok := gitrepo.ProjectSubtree(worktree.Toplevel, worktree.WorktreePath, root.Path); ok {
					root.Path = place
					roots = append(roots, root)
				}
			}
		}
		out[i].Roots = roots
	}
	return out
}
