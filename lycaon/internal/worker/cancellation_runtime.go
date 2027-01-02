package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workspace"
)

// SpaceReserveReleaser frees room set aside for finishing a cancel on a full volume.
type SpaceReserveReleaser interface {
	ReleaseSpaceReserve() bool
}

var _ SpaceReserveReleaser = (*workspace.Manager)(nil)

// WorkerRuntimeSettler proves a worker's view and writers are gone before cancellation commits.
type WorkerRuntimeSettler interface {
	SettleBranchRuntime(ctx context.Context, root string, publish func()) workspace.RuntimeSettlement
}

var _ WorkerRuntimeSettler = (*workspace.Manager)(nil)

// CanceledWorkRetainer keeps a canceled worker's unpromoted bytes before its tree is deleted.
type CanceledWorkRetainer interface {
	RetainCanceledWork(ctx context.Context, jobID, root, baselinePath string, primary projectroot.RootRef) error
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

// settleCanceledRuntime runs on every cancellation path because each one finishes here. On
// failure the job stays cancel-requested, so maintenance retries it and its data stays put.
func (b *BranchService) settleCanceledRuntime(ctx context.Context, jobID string, publish func()) workspace.RuntimeSettlement {
	read, _, readErr := b.store.readTask(ctx, jobID)
	task, err := jobstate.ReadableTask(read, readErr)
	if err != nil {
		return workspace.RuntimeSettlement{Err: err}
	}
	if task == nil || task.Status.IsTerminal() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return workspace.RuntimeSettlement{}
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	var settlement workspace.RuntimeSettlement
	if settler, ok := ws.(WorkerRuntimeSettler); ok {
		settlement = settler.SettleBranchRuntime(ctx, task.WorkspaceRoot, publish)
		if settlement.Err != nil {
			return settlement
		}
	} else {
		publish()
	}
	if settlement.Err = workspace.RefuseMountedBranch(task.WorkspaceRoot); settlement.Err != nil {
		return settlement
	}
	if retainer, ok := ws.(CanceledWorkRetainer); ok {
		primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
		settlement.Err = retainer.RetainCanceledWork(ctx, jobID, task.WorkspaceRoot, task.WorkspaceBaselinePath, primary)
	}
	return settlement
}
