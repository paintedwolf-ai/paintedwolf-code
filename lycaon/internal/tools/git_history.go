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

// GitView binds one command to the worker folder selected before launch.
type GitView struct {
	dir, branch, root string
}

// MutationRoot checks the repository chosen by the command against its prepared view.
func (v GitView) MutationRoot(tc ToolContext) (string, error) {
	if tc.Identity.WorkerJobID == "" {
		return HostWriteRoot(tc), nil
	}
	if v.dir == "" || v.branch != tc.Source.WorkerBranchID || v.root != tc.Source.ActiveRootID {
		return "", gitViewUnavailable(privategit.ErrIdentityMismatch)
	}
	return v.dir, nil
}

// PrepareGitView opens the addressed root once for all operations in the command.
func PrepareGitView(ctx context.Context, tc ToolContext, manager *privategit.Manager) (GitView, func() error, error) {
	root := HostWriteRoot(tc)
	if tc.Source.WorkerBranchID == "" || tc.Source.WorkerBranchRoot == "" {
		return GitView{}, nil, gitViewUnavailable(privategit.ErrIdentityMismatch)
	}
	if len(tc.Source.Roots) > 1 {
		rel, _, err := projectroot.WorkerBranchRelative(tc.Source.Roots, tc.Source.ActiveRootID, ".")
		if err != nil {
			return GitView{}, nil, gitViewUnavailable(err)
		}
		root = filepath.Join(root, rel)
	}
	dir, finish, managed, err := privategit.PrepareManagerViewOperation(ctx, manager, root, tc.Source.WorkerBranchID)
	if err != nil {
		return GitView{}, nil, gitViewUnavailable(err)
	}
	if !managed {
		return GitView{}, nil, gitViewUnavailable(privategit.ErrIdentityMismatch)
	}
	view := GitView{dir: dir, branch: tc.Source.WorkerBranchID, root: tc.Source.ActiveRootID}
	return view, func() error {
		if err := finish(); err != nil {
			return gitViewSyncFailed(err)
		}
		return nil
	}, nil
}

func gitViewUnavailable(cause error) error {
	return gitViewError(map[string]any{"reason": "git_view_unavailable", "git_view_unavailable": true}, cause)
}

func gitViewSyncFailed(cause error) error {
	return gitViewError(map[string]any{"reason": "git_view_sync_failed", "git_view_sync_failed": true}, cause)
}

func gitViewError(data map[string]any, cause error) error {
	return errors.Join(&toolrejection.ToolReject{Code: policycode.GitOperationPrecondition, Data: data}, cause)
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
