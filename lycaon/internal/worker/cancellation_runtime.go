package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpaceReserveReleaser frees room set aside for finishing a cancel on a full volume.
type SpaceReserveReleaser interface {
	ReleaseSpaceReserve() bool
}

var _ SpaceReserveReleaser = (*workspace.Manager)(nil)

// WorkerRuntimeSettler proves a worker's view and writers are gone before cancellation commits.
type WorkerRuntimeSettler interface {
	SettleBranchRuntime(ctx context.Context, jobID, root string) error
}

// CanceledWorkRetainer keeps a canceled worker's unpromoted bytes before its tree is deleted.
type CanceledWorkRetainer interface {
	RetainCanceledWork(ctx context.Context, tree workspace.StoppedBranch) error
}

var _ CanceledWorkRetainer = (*workspace.Manager)(nil)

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

// settleCanceledRuntime runs on every cancellation path because each one finishes here, and for a
// failed round whose changes no checkpoint holds. On failure the job does not end: maintenance retries
// a requested cancel, and its data stays put.
func (b *BranchService) settleCanceledRuntime(ctx context.Context, jobID string) error {
	task, ok := b.store.getTask(ctx, jobID)
	if !ok || task.Status.IsTerminal() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil
	}
	b.mu.Lock()
	ws, lanes := b.workerWorkspace, b.lanes
	b.mu.Unlock()
	if settler, ok := ws.(WorkerRuntimeSettler); ok {
		if err := settler.SettleBranchRuntime(ctx, jobID, task.WorkspaceRoot); err != nil {
			return err
		}
	}
	if err := workspace.RefuseMountedBranch(task.WorkspaceRoot); err != nil {
		return err
	}
	if retainer, ok := ws.(CanceledWorkRetainer); ok {
		primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
		return retainer.RetainCanceledWork(ctx, workspace.StoppedBranch{
			JobID: jobID, Root: task.WorkspaceRoot, BaselinePath: task.WorkspaceBaselinePath, Primary: primary, Stays: lanes.Holds(ctx, task),
		})
	}
	return nil
}

// retainFailedChanges moves a failed round's changes to the recovery folder when no checkpoint could
// hold them and its workspace goes away. On failure the round has not ended, and its data stays put.
func (b *BranchService) retainFailedChanges(ctx context.Context, task *api.WorkerTask, kept keptChanges) error {
	b.mu.Lock()
	lanes := b.lanes
	b.mu.Unlock()
	if !kept.unpublished || lanes.Holds(ctx, task) {
		return nil
	}
	return b.settleCanceledRuntime(ctx, task.ID)
}
