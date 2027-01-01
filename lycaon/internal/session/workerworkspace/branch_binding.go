package workerworkspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// The job's recorded address supplies the identity. A command may later
// address a repository within the branch, but cannot select its holder.
func (m *Service) bindTaskBranch(ctx context.Context, tc *tools.ToolContext, task *api.WorkerTask, child string) error {
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" || task.ID == "" || task.ID != tc.Identity.WorkerJobID ||
		workercontext.Job(ctx) != "" && workercontext.Job(ctx) != task.ID ||
		child != "" && task.ChildSessionID != child ||
		tc.Identity.ParentSessionID != "" && task.ParentSessionID != tc.Identity.ParentSessionID {
		return fmt.Errorf("%w: worker branch does not belong to this invocation", ErrTaskUnavailable)
	}
	if m.branches != nil {
		if err := m.checkBranch(ctx, root); err != nil {
			tc.Source.BranchWorkspace = nil
			return err
		}
	}
	layout, err := workspace.LoadBranchLayout(root)
	if err != nil {
		tc.Source.BranchWorkspace = nil
		return err
	}
	state, err := m.branchState(root)
	if err != nil {
		return err
	}
	tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	tc.Source.WorkerSourceRoots = workerSourceRootPaths(layout.Roots)
	tc.Source.Roots = namedAsInProject(layout.Roots, tc.Source.Roots)
	tc.Source.WorkerBranchRoot = root
	tc.Source.WorkerBranchName = workspace.BranchName(root)
	tc.Source.WorkerBranchID = string(enginepaths.BranchNameOf(root))
	tc.Source.RecordViewProcess = workspace.BranchProcessRecorder(root)
	tc.Source.WorkerViewBoundary = workspace.BranchViewBoundary(root)
	tc.Source.WorkerBaselinePath = task.WorkspaceBaselinePath
	tc.Source.BranchWorkspace = state
	return nil
}

// namedAsInProject returns the folders of a branch under the names that the
// project gives them now. The branch record says which folders it has.
func namedAsInProject(branch, current []projectroot.RootRef) []projectroot.RootRef {
	named := slices.Clone(branch)
	for i := range named {
		if root, ok := projectroot.RootRefByID(current, named[i].ID); ok {
			named[i].Label, named[i].Variable = root.Label, root.Variable
		}
	}
	return named
}

// Folders returns those of the project's folders that the calls of a chat
// reach. A worker with a branch has the folders that the branch was made from.
func (m *Service) Folders(ctx context.Context, sess *api.Session, current []projectroot.RootRef) ([]projectroot.RootRef, error) {
	jobID := workercontext.Job(ctx)
	if m == nil || m.tasks == nil || jobID == "" || !sess.IsWorkerChild() {
		return current, nil
	}
	task, err := m.readTask(ctx, jobID)
	if err != nil {
		return nil, err
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return current, nil
	}
	layout, err := workspace.LoadBranchLayout(root)
	if errors.Is(err, os.ErrNotExist) {
		return current, nil
	}
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(current), func(folder projectroot.RootRef) bool {
		_, ok := projectroot.RootRefByID(layout.Roots, folder.ID)
		return !ok
	}), nil
}
