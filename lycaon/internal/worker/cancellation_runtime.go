package worker

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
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
	SettleBranchRuntime(ctx context.Context, root string, publish func()) error
}

// CanceledWorkRetainer keeps a canceled worker's unpromoted bytes before its tree is deleted.
type CanceledWorkRetainer interface {
	RetainCanceledWork(ctx context.Context, jobID, root, baselinePath string, primary projectroot.RootRef) error
}

// RecoveredWorkReader reports paths already preserved in the recovery folder for a job.
type RecoveredWorkReader interface {
	RecoveredWorkPaths(jobID string) ([]string, bool)
}

var _ CanceledWorkRetainer = (*workspace.Manager)(nil)
var _ RecoveredWorkReader = (*workspace.Manager)(nil)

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
// needsRetention reports whether the canceled round still has unpublished work that must be
// copied into the recovery folder before the tree can be released.
func (b *BranchService) settleCanceledRuntime(ctx context.Context, jobID string, publish func(), needsRetention func() bool) (retained bool, err error) {
	task, ok, err := b.store.readTask(ctx, jobID)
	if err != nil {
		return false, err
	}
	if !ok || task.Status.IsTerminal() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return false, nil
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if settler, ok := ws.(WorkerRuntimeSettler); ok {
		if err := settler.SettleBranchRuntime(ctx, task.WorkspaceRoot, publish); err != nil {
			return false, err
		}
	} else {
		publish()
	}
	if err := workspace.RefuseMountedBranch(task.WorkspaceRoot); err != nil {
		return false, err
	}
	if needsRetention != nil && !needsRetention() {
		return false, nil
	}
	if retainer, ok := ws.(CanceledWorkRetainer); ok {
		primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
		if err := retainer.RetainCanceledWork(ctx, jobID, task.WorkspaceRoot, task.WorkspaceBaselinePath, primary); err != nil {
			return false, err
		}
		// Mounted views settled at startup are skipped by RetainCanceledWork;
		// only report retained=true when a materialized tree was retained now.
		if meta, mErr := workspace.LoadJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot)); mErr == nil && meta.PreparationKind == adapter.PreparationMounted {
			return false, nil
		}
		return true, nil
	}
	return false, nil
}

// retainUnpublishedWork copies unpublished changes from a failed round into the
// recovery folder when checkpoint publication could not hold them.
func (b *BranchService) retainUnpublishedWork(ctx context.Context, task *api.WorkerTask) (bool, error) {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return false, nil
	}
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	retainer, ok := ws.(CanceledWorkRetainer)
	if !ok {
		return false, nil
	}
	primary := projectroot.RootRef{ID: task.WorkspaceRootID, Path: task.WorkspacePath, IsPrimary: true}
	if err := retainer.RetainCanceledWork(ctx, task.ID, task.WorkspaceRoot, task.WorkspaceBaselinePath, primary); err != nil {
		return false, err
	}
	return true, nil
}

func (b *BranchService) recoveredWorkPaths(jobID string) ([]string, bool) {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	reader, ok := ws.(RecoveredWorkReader)
	if !ok {
		return nil, false
	}
	return reader.RecoveredWorkPaths(jobID)
}
