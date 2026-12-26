package tools

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// PrepareGitView checks the requested directory against the job's recorded
// branch. A Git command can change directories, never branch identity.
func PrepareGitView(ctx context.Context, tc ToolContext, manager *privategit.Manager) (string, func() error, bool, error) {
	root := HostWriteRoot(tc)
	if tc.Identity.WorkerJobID != "" && tc.Source.WorkerBranchRoot != "" && tc.Source.WorkerBranchID == "" {
		return "", nil, false, gitViewError("git_view_unavailable", privategit.ErrIdentityMismatch)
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
