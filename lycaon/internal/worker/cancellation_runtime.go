package worker

import (
	"context"
	"errors"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpaceReserve is room set aside for finishing a cancel on a full volume.
type SpaceReserve interface {
	HoldSpaceReserve() bool
	ReleaseSpaceReserve() bool
}

// StoppedBranchReleaser ends a stopped worker's writers, then proves its view is gone and keeps what
// no checkpoint holds before cancellation commits.
type StoppedBranchReleaser interface {
	EndBranchWriters(ctx context.Context, root string) error
	ReleaseStoppedBranch(ctx context.Context, branch workspace.StoppedBranch) (*recovery.InterruptedWorkingRecord, error)
}

// retryOnFullDisk gives a cancellation write one more try with the reserve freed. A worker that
// filled the volume the database shares must still be cancelable, or nothing can free the space.
func (b *BranchService) retryOnFullDisk(write func() error) error {
	err := write()
	if !db.IsDiskFull(err) && !errors.Is(err, syscall.ENOSPC) {
		return err
	}
	if ws := b.workspaces(); ws != nil && ws.ReleaseSpaceReserve() {
		return write()
	}
	return err
}

// keepStoppedChanges publishes what a stopped round changed. It runs while the view is held, because
// a released view has nothing left to publish, and after the worker's writers ended, so nothing is
// written behind the checkpoint.
func (b *BranchService) keepStoppedChanges(ctx context.Context, task *api.WorkerTask) (keptChanges, error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}, nil
	}
	if ws := b.workspaces(); ws != nil {
		if err := ws.EndBranchWriters(ctx, task.WorkspaceRoot); err != nil {
			return keptChanges{}, err
		}
	}
	return b.keepChanges(ctx, task)
}

// releaseStoppedRuntime runs on every cancellation path because each one finishes here. On failure
// the job stays cancel-requested, so maintenance retries it and its data stays put. The record is of
// changes that went to the recovery folder because no checkpoint could hold them.
func (b *BranchService) releaseStoppedRuntime(ctx context.Context, task *api.WorkerTask, kept keptChanges) (*recovery.InterruptedWorkingRecord, error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil, nil
	}
	ws := b.workspaces()
	if ws == nil {
		return nil, workspace.RefuseMountedBranch(task.WorkspaceRoot)
	}
	held, err := b.holdsLane(ctx, task)
	if err != nil {
		return nil, err
	}
	branch := workspace.StoppedBranch{
		JobID: task.ID, Root: task.WorkspaceRoot, BaselinePath: task.WorkspaceBaselinePath,
		Primary: projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true},
		Stays:   held,
		// A tree about to be deleted is compared even when the view reported no changes.
		Unpublished: kept.unpublished || (kept.checkpointID == "" && !held),
	}
	var recovered *recovery.InterruptedWorkingRecord
	err = b.retryOnFullDisk(func() (err error) {
		recovered, err = ws.ReleaseStoppedBranch(ctx, branch)
		return err
	})
	return recovered, err
}

// recoverFailedChanges reports the changes of a failed round that no checkpoint holds. A lane whose
// workspace is there keeps them for its next round. Otherwise the branch is released as a stopped one is,
// which moves them to the recovery folder or finds what an earlier release moved there.
func (b *BranchService) recoverFailedChanges(ctx context.Context, task *api.WorkerTask, kept keptChanges) (*api.WorkerChangeReport, error) {
	if kept.checkpointID != "" || !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil, nil
	}
	present, err := workspace.BranchTreePresent(task.WorkspaceRoot)
	if err != nil || (present && !kept.unpublished) {
		return nil, err
	}
	held, err := b.holdsLane(ctx, task)
	if err != nil {
		return nil, err
	}
	result := &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{}}
	b.recordStoppedChanges(ctx, task, kept, result)
	if present && held {
		result.ChangeReport.WorkspaceDirty = true
		return result.ChangeReport, nil
	}
	recovered, err := b.releaseStoppedRuntime(ctx, task, kept)
	if err != nil || recovered == nil {
		return nil, err
	}
	b.recordRecoveredChanges(ctx, task, recovered, result)
	return result.ChangeReport, nil
}
