package tools

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// PrepareGitView checks the requested directory against the job's recorded
// branch. A Git command can change directories, never branch identity.
func PrepareGitView(ctx context.Context, tc ToolContext, manager *privategit.Manager) (string, func() error, bool, error) {
	root := HostWriteRoot(tc)
	if tc.Identity.WorkerJobID != "" && tc.Source.WorkerBranchRoot != "" && tc.Source.WorkerBranchID == "" {
		return "", nil, false, gitViewError("git_view_unavailable", privategit.ErrIdentityMismatch)
	}
	if tc.Source.WorkerBranchRoot != "" && len(tc.Source.Roots) > 1 {
		rel, _, err := projectroot.WorkerBranchRelative(tc.Source.Roots, tc.Source.ActiveRootID, ".")
		if err != nil {
			return "", nil, false, gitViewError("git_view_unavailable", err)
		}
		root = filepath.Join(root, rel)
	}
	dir, finish, managed, err := privategit.PrepareManagerViewOperation(ctx, manager, root, tc.Source.WorkerBranchID)
	if err != nil {
		return "", nil, managed, gitViewError("git_view_unavailable", err)
	}
	return dir, func() error {
		if err := finish(); err != nil {
			return gitViewError("git_view_sync_failed", err)
		}
		return nil
	}, managed, nil
}

func gitViewError(reason string, cause error) error {
	return errors.Join(&toolrejection.ToolReject{Code: policycode.GitOperationPrecondition, Data: map[string]any{"reason": reason, reason: true}}, cause)
}

// FinishGitView keeps a failed synchronization visible even if Git also failed.
func FinishGitView(finish func() error, prior error) error {
	if err := finish(); err != nil {
		return errors.Join(err, prior)
	}
	return prior
}

// GitHistoryContext supplies invocation identity without teaching Git about tools.
func GitHistoryContext(ctx context.Context, tc ToolContext, privWorktree string) (context.Context, error) {
	ledger := tc.Source.GitMutations
	if ledger == nil {
		return ctx, nil
	}
	roots := make([]sourceledger.RootSpec, 0, len(tc.Source.Roots)+2)
	for _, root := range tc.Source.Roots {
		branch, err := tc.SourceBranch(root.ID)
		if err != nil {
			return nil, err
		}
		roots = append(roots, sourceledger.RootSpec{ID: root.ID, Path: root.Path, BranchID: branch})
		active := root.ID == tc.Source.ActiveRootID || tc.Source.ActiveRootID == "" && root.IsPrimary
		if active && privWorktree != "" && privWorktree != root.Path {
			roots = append(roots, sourceledger.RootSpec{ID: root.ID, Path: privWorktree, BranchID: branch})
		}
	}
	return ledger.GitMutationContext(ctx, tc.Identity.ProjectID, roots, sourceledger.Contributor{
		Origin: api.SourceChangeOriginAgent, SessionID: tc.Identity.SessionID, Turn: tc.Identity.UserTurn,
		ToolCallID: tc.Identity.ToolCallID, ToolName: tc.Invocation.ToolName, JobID: tc.Identity.WorkerJobID,
	}), nil
}
