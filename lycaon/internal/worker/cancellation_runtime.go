package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpaceReserveReleaser frees room set aside for finishing a cancel on a full volume.
type SpaceReserveReleaser interface {
	ReleaseSpaceReserve() bool
}

var _ SpaceReserveReleaser = (*workspace.Manager)(nil)

// StoppedBranchReleaser ends a stopped worker's programs, then proves that its view is gone before the
// stop commits. A branch that stays can publish again.
type StoppedBranchReleaser interface {
	EndBranchWriters(ctx context.Context, root string) error
	MountedViewReleased(root string) (bool, error)
	ReleaseStoppedBranch(ctx context.Context, jobID, root string, stays bool) (workspace.StoppedBranchRelease, error)
}

var _ StoppedBranchReleaser = (*workspace.Manager)(nil)

// retryOnFullDisk gives a cancellation write one more try with the reserve freed. A worker that
// filled the volume the database shares must still be cancelable, or nothing can free the space.
func (b *BranchService) retryOnFullDisk(write func() error) error {
	err := write()
	if !db.IsDiskFull(err) {
		return err
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if releaser, ok := ws.(SpaceReserveReleaser); ok && releaser.ReleaseSpaceReserve() {
		return write()
	}
	return err
}

func (b *BranchService) stoppedBranchReleaser() (StoppedBranchReleaser, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	releaser, ok := b.workerWorkspace.(StoppedBranchReleaser)
	return releaser, ok
}

// keepStoppedChanges publishes what a stopped round changed. It runs while the view is held, because
// a released view has nothing left to publish, and after the worker's programs ended, so nothing is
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

// releaseStoppedRuntime runs on every cancellation path because each one finishes here. On failure the
// job stays cancel-requested and maintenance retries it. Files are never such a failure: they stay
// where they are, and the round ends.
func (b *BranchService) releaseStoppedRuntime(ctx context.Context, task *api.WorkerTask, kept keptChanges) (workspace.StoppedBranchRelease, error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return workspace.StoppedBranchRelease{Files: workspace.StoppedFilesNone}, nil
	}
	held, err := b.holdsLane(ctx, task)
	if err != nil {
		return workspace.StoppedBranchRelease{}, err
	}
	if releaser, ok := b.stoppedBranchReleaser(); ok {
		return releaser.ReleaseStoppedBranch(ctx, task.ID, task.WorkspaceRoot, held || kept.any())
	}
	if err := workspace.RefuseMountedBranch(task.WorkspaceRoot); err != nil {
		return workspace.StoppedBranchRelease{}, err
	}
	return workspace.StoppedBranchRelease{Files: workspace.StoppedFilesNone}, nil
}
