package worker

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// TaskRootRefs returns a worker's captured or attached roots.
// Jobs belonging to a chat use the folders recorded at job creation (which already
// reflect any chat worktree binding) and never fall back to the project's registered
// folders.
func TaskRootRefs(ctx context.Context, task *api.WorkerTask, projects ProjectStore) []projectroot.RootRef {
	if task == nil {
		return nil
	}
	if branchRoot := strings.TrimSpace(task.WorkspaceRoot); branchRoot != "" {
		// The recorded topology outlives the tree, which retention may reclaim.
		roots, err := workspace.LoadBranchRoots(branchRoot)
		if err != nil {
			return nil
		}
		return roots
	}
	if refs := rootRefsFromTask(task.WorkspaceRoots); len(refs) > 0 {
		return refs
	}
	if strings.TrimSpace(task.ParentSessionID) == "" && projects != nil && strings.TrimSpace(task.ProjectID) != "" {
		if p, err := projects.Get(ctx, task.ProjectID); err == nil && p != nil {
			if refs := project.RootRefsFrom(p); len(refs) > 0 {
				return refs
			}
		}
	}
	path := strings.TrimSpace(task.WorkspacePath)
	rootID := strings.TrimSpace(task.WorkspaceRootID)
	if path == "" || rootID == "" {
		return nil
	}
	return []projectroot.RootRef{{
		ID:        rootID,
		Label:     filepath.Base(filepath.Clean(path)),
		Path:      path,
		IsPrimary: true,
	}}
}

func workerWorkspaceRoots(refs []projectroot.RootRef) ([]api.WorkerJobRoot, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]api.WorkerJobRoot, 0, len(refs))
	for _, r := range refs {
		out = append(out, api.WorkerJobRoot{
			ID:        strings.TrimSpace(r.ID),
			Label:     r.Label,
			Variable:  r.Variable,
			Path:      strings.TrimSpace(r.Path),
			IsPrimary: r.IsPrimary,
			External:  r.External,
			Outside:   r.Outside,
		})
	}
	if err := jobstate.ValidateWorkspaceRoots(out); err != nil {
		return nil, err
	}
	return out, nil
}

func rootRefsFromTask(roots []api.WorkerJobRoot) []projectroot.RootRef {
	if len(roots) == 0 || jobstate.ValidateWorkspaceRoots(roots) != nil {
		return nil
	}
	out := make([]projectroot.RootRef, 0, len(roots))
	for _, r := range roots {
		out = append(out, projectroot.RootRef{
			ID:        strings.TrimSpace(r.ID),
			Label:     r.Label,
			Variable:  r.Variable,
			Path:      strings.TrimSpace(r.Path),
			IsPrimary: r.IsPrimary,
			External:  r.External,
			Outside:   r.Outside,
		})
	}
	return out
}
