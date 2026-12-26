package workerlane

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// JobLookup reads a job's promotion state.
type JobLookup interface {
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
}

// M14State reads lane readiness from branch claim state and landing state from
// the job's merge status.
type M14State struct {
	Jobs JobLookup
}

// NewM14State reads branch state from the workspace package.
func NewM14State(jobs JobLookup) M14State {
	return M14State{Jobs: jobs}
}

// PromotionUnsettled reports a landing still applying or rebasing.
func (s M14State) PromotionUnsettled(ctx context.Context, jobID string) (bool, error) {
	task, ok, err := s.Jobs.ReadTask(ctx, strings.TrimSpace(jobID))
	if err != nil || !ok {
		return false, err
	}
	switch task.MergeStatus {
	case api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
		return true, nil
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusAborted, api.WorkerMergeStatusMerged,
		api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusRejected, "":
		return false, nil
	default:
		return true, fmt.Errorf("unknown worker merge status %q", task.MergeStatus)
	}
}

// Branch reads the claim and origin from one branch record.
func (s M14State) Branch(_ context.Context, root string) (workspace.BranchState, error) {
	return workspace.BranchWorkspaceState(root)
}

// RecoveryCause applies only to a branch named by a recorded preparation.
func RecoveryCause(state workspace.BranchState, err error) workerstate.RecoveryCause {
	if err != nil || state.Availability == workspace.BranchUnknown || state.Availability == workspace.BranchAbsent {
		return workerstate.RecordUnavailable
	}
	if state.NeedsRecovery() {
		return workerstate.RecoveryNeeded
	}
	return workerstate.NoRecovery
}

var _ LaneState = M14State{}
