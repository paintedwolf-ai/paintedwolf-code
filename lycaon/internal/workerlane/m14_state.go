package workerlane

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/claim"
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
	// BranchState returns a branch's recorded claim snapshot.
	BranchState func(root string) (claim.WorkspaceStateSnapshot, bool)
	// BranchOrigin reads where a branch started and whether it can return.
	BranchOrigin func(root string) (workspace.BranchOrigin, error)
	// BranchHolds names the checkpoints a branch's next one is built on.
	BranchHolds func(root string, settled workspace.SettledCheckpoint) ([]string, error)
	// Held reports a branch an earlier engine left that has not recovered.
	Held func(root string) bool
}

// NewM14State reads branch state from the workspace package.
func NewM14State(jobs JobLookup) M14State {
	return M14State{Jobs: jobs, BranchOrigin: workspace.ReadBranchOrigin, BranchHolds: workspace.BranchStartsFrom, Held: workspace.BranchHeld, BranchState: workspace.BranchWorkspaceState}
}

// PromotionUnsettled reports a landing still applying.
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

// RecoveryCause classifies whether a lane needs recovery and whether its
// branch metadata record is unavailable on disk. A lane held since engine start
// has no state of its own yet.
func (s M14State) RecoveryCause(_ context.Context, root string) (workerstate.RecoveryCause, error) {
	if s.Held != nil && s.Held(root) {
		return workerstate.RecoveryNeeded, nil
	}
	snap, ok := s.BranchState(root)
	if !ok {
		if _, err := os.Lstat(root); err == nil || !errors.Is(err, os.ErrNotExist) {
			return workerstate.RecordUnavailable, nil
		}
		return workerstate.NoRecovery, nil
	}
	if snap.Readiness == claim.StateRecoveryRequired || snap.Readiness == claim.StateFailedPreparation {
		return workerstate.RecoveryNeeded, nil
	}
	return workerstate.NoRecovery, nil
}

// Readiness reports a lane that needs recovery.
func (s M14State) Readiness(ctx context.Context, root string) (bool, error) {
	cause, err := s.RecoveryCause(ctx, root)
	return cause != workerstate.NoRecovery, err
}

// Origin reads where a lane branch started from its own record.
func (s M14State) Origin(_ context.Context, root string) (workspace.BranchOrigin, error) {
	return s.BranchOrigin(root)
}

// Holds names the checkpoints a lane's next one is built on.
func (s M14State) Holds(_ context.Context, root string, settled workspace.SettledCheckpoint) ([]string, error) {
	return s.BranchHolds(root, settled)
}

var _ LaneState = M14State{}
