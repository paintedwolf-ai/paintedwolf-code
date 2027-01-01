package workerworkspace

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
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
	tc.Source.Roots = layout.Roots
	tc.Source.WorkerBranchRoot = root
	tc.Source.WorkerBranchName = workspace.BranchName(root)
	tc.Source.WorkerBranchID = string(enginepaths.BranchNameOf(root))
	tc.Source.RecordViewProcess = workspace.BranchProcessRecorder(root)
	tc.Source.WorkerViewBoundary = workspace.BranchViewBoundary(root)
	tc.Source.WorkerBaselinePath = task.WorkspaceBaselinePath
	tc.Source.BranchWorkspace = state
	if !tc.Source.ReadOnly {
		_, err = m.BindPreparedBranch(root, task.ID, child)
	}
	return err
}
