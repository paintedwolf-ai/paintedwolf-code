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
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
	bindBranchFolders(tc, root, layout)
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

func bindBranchFolders(tc *tools.ToolContext, root string, layout workspace.SandboxLayout) {
	tc.Source.Roots = namedAsInProject(layout.Roots, tc.Source.Roots)
	tc.Source.WorkerBranchRoot = root
}

// Folders returns those of the project's folders that the programs of a chat
// find in an environment variable. A worker with a branch has the folders that
// the branch was made from.
func (m *Service) Folders(ctx context.Context, sess *api.Session, current []projectroot.RootRef) ([]projectroot.RootRef, error) {
	if m == nil || sess == nil {
		return current, nil
	}
	call := tools.ToolContext{Source: tools.InvocationSource{Roots: current, ActiveRootID: sess.WorkspaceRootID}}
	if err := m.bindListedBranch(ctx, sess, &call); err != nil {
		return nil, err
	}
	named := projectpaths.NamedFolders(call)
	return slices.DeleteFunc(slices.Clone(current), func(folder projectroot.RootRef) bool {
		return !slices.ContainsFunc(named, func(n projectpaths.NamedFolder) bool { return n.Root.ID == folder.ID })
	}), nil
}

// A branch that is not made yet, or is gone, narrows nothing.
func (m *Service) bindListedBranch(ctx context.Context, sess *api.Session, call *tools.ToolContext) error {
	jobID := workercontext.Job(ctx)
	if m.tasks == nil || jobID == "" || !sess.IsWorkerChild() {
		return nil
	}
	task, err := m.readTask(ctx, jobID)
	if err != nil {
		return err
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" {
		return nil
	}
	layout, err := workspace.LoadBranchLayout(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	bindBranchFolders(call, root, layout)
	return nil
}
