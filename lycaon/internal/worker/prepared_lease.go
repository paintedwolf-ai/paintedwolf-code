package worker

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/workspace"
)

// LeasePreparedBranch opens a preparation before any job has used it.
// Its own checkpoint is the only possible restore source.
func (b *BranchService) LeasePreparedBranch(ctx context.Context, workerID string, generation int64, restore bool) (*BranchLease, bool, error) {
	prep, err := b.store.queries.GetLatestWorkerWorkspacePreparation(ctx, workerID)
	if err != nil {
		return nil, false, err
	}
	if prep.Generation != generation {
		return nil, false, errors.New("worker preparation changed")
	}
	root := prep.PreparationRef
	release, err := workspace.AcquireBranchUse(ctx, root)
	if err != nil {
		return nil, false, err
	}
	lease := &BranchLease{Root: root, release: release}
	rebuilt, err := b.openPreparedTree(ctx, root, restore)
	if err != nil {
		lease.Release()
		return nil, false, err
	}
	return lease, rebuilt, nil
}

func (b *BranchService) openPreparedTree(ctx context.Context, root string, restore bool) (bool, error) {
	state, err := workspace.BranchWorkspaceState(root)
	if err != nil {
		return false, err
	}
	if state.NeedsRecovery() {
		return false, ErrWorkerBranchUnread
	}
	switch state.Availability {
	case workspace.BranchPresent:
		return false, nil
	case workspace.BranchLost:
		return false, ErrWorkerBranchGone
	case workspace.BranchEvicted:
		if !restore {
			return false, ErrWorkerBranchCleared
		}
		ws := b.workspaces()
		if ws == nil {
			return false, ErrWorkerBranchUnread
		}
		rebuilt, err := ws.RebuildRecoveredBranch(ctx, root)
		if err != nil {
			return false, err
		}
		if _, err := workspace.LoadBranchLayout(root); err != nil {
			return false, err
		}
		return rebuilt, nil
	default:
		return false, ErrWorkerBranchUnread
	}
}
