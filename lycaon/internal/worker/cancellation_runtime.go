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

var _ SpaceReserve = (*workspace.Manager)(nil)

// StoppedBranchReleaser ends a stopped worker's writers, then proves its view is gone and keeps what
// no checkpoint holds before cancellation commits.
type StoppedBranchReleaser interface {
	EndBranchWriters(ctx context.Context, root string) error
	ReleaseStoppedBranch(ctx context.Context, branch workspace.StoppedBranch) (*recovery.InterruptedWorkingRecord, error)
}

var _ StoppedBranchReleaser = (*workspace.Manager)(nil)

// retryOnFullDisk gives a cancellation write one more try with the reserve freed. A worker that
// filled the volume the database shares must still be cancelable, or nothing can free the space.
func (b *BranchService) retryOnFullDisk(write func() error) error {
	err := write()
	if !db.IsDiskFull(err) && !errors.Is(err, syscall.ENOSPC) {
		return err
	}
	if reserve, ok := b.spaceReserve(); ok && reserve.ReleaseSpaceReserve() {
		return write()
	}
	return err
}

func (b *BranchService) spaceReserve() (SpaceReserve, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	reserve, ok := b.workerWorkspace.(SpaceReserve)
	return reserve, ok
}

// keepStoppedChanges publishes what a stopped round changed. It runs while the view is held, because
// a released view has nothing left to publish, and after the worker's writers ended, so nothing is
// written behind the checkpoint.
func (b *BranchService) keepStoppedChanges(ctx context.Context, task *api.WorkerTask) (keptChanges, error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}, nil
	}
	if releaser, ok := b.stoppedBranchReleaser(); ok {
		if err := releaser.EndBranchWriters(ctx, task.WorkspaceRoot); err != nil {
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
	releaser, ok := b.stoppedBranchReleaser()
	if !ok {
		return nil, workspace.RefuseMountedBranch(task.WorkspaceRoot)
	}
	held, err := b.holdsLane(ctx, task)
	if err != nil {
		return nil, err
	}
	branch := workspace.StoppedBranch{
		JobID: task.ID, Root: task.WorkspaceRoot, BaselinePath: task.WorkspaceBaselinePath,
		Primary: projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true},
		// A tree about to be deleted is compared even when the view reported no changes.
		Unpublished: kept.unpublished || (kept.checkpointID == "" && !held),
	}
	var recovered *recovery.InterruptedWorkingRecord
	err = b.retryOnFullDisk(func() (err error) {
		recovered, err = releaser.ReleaseStoppedBranch(ctx, branch)
		return err
	})
	return recovered, err
}

// recoverFailedChanges moves a failed round's changes to the recovery folder when no checkpoint could
// hold them and its branch goes away, and reports them. A lane stays, and its next round goes on with them.
func (b *BranchService) recoverFailedChanges(ctx context.Context, task *api.WorkerTask, kept keptChanges) (*api.WorkerChangeReport, error) {
	if !kept.unpublished {
		return nil, nil
	}
	if held, err := b.holdsLane(ctx, task); err != nil || held {
		return nil, err
	}
	result := &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{}}
	b.recordStoppedChanges(ctx, task, kept, result)
	recovered, err := b.releaseStoppedRuntime(ctx, task, kept)
	if err != nil || recovered == nil {
		return nil, err
	}
	b.recordRecoveredChanges(ctx, task, recovered, result)
	return result.ChangeReport, nil
}

func (b *BranchService) stoppedBranchReleaser() (StoppedBranchReleaser, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	releaser, ok := b.workerWorkspace.(StoppedBranchReleaser)
	return releaser, ok
}
