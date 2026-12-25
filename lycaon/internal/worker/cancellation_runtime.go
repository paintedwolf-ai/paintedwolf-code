package worker

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpaceReserve is room set aside for finishing a cancel on a full volume.
type SpaceReserve interface {
	HoldSpaceReserve() bool
	ReleaseSpaceReserve() bool
}

// StoppedBranchReleaser ends a stopped worker's writers, then proves that its view is gone before the
// stop commits.
type StoppedBranchReleaser interface {
	EndBranchWriters(ctx context.Context, root string) error
	ReleaseStoppedBranch(ctx context.Context, root string) (*recovery.InterruptedWorkingRecord, error)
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
			return leaveUnderDamagedRecord(task.ID, err)
		}
	}
	return b.keepChanges(ctx, task)
}

// releaseStoppedRuntime runs on every cancellation path because each one finishes here. On failure
// the job stays cancel-requested, and maintenance retries it. Files are never such a failure: they stay
// where they are, and the round ends. The record is of the work of a view that was lost.
func (b *BranchService) releaseStoppedRuntime(ctx context.Context, task *api.WorkerTask) (*recovery.InterruptedWorkingRecord, error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil, nil
	}
	ws := b.workspaces()
	if ws == nil {
		return nil, workspace.RefuseMountedBranch(task.WorkspaceRoot)
	}
	var recovered *recovery.InterruptedWorkingRecord
	err := b.retryOnFullDisk(func() (err error) {
		recovered, err = ws.ReleaseStoppedBranch(ctx, task.WorkspaceRoot)
		return err
	})
	return recovered, err
}

// failedChanges reports the changes of a failed round that no checkpoint holds: those that stay in its
// workspace, or those of a lost view. The round fails whatever becomes of them.
func (b *BranchService) failedChanges(ctx context.Context, task *api.WorkerTask, kept keptChanges) *api.WorkerChangeReport {
	if kept.checkpointID != "" || !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return nil
	}
	result := &api.WorkerResult{ChangeReport: &api.WorkerChangeReport{}}
	if kept.stay {
		b.recordStoppedChanges(ctx, task, kept, result)
		return result.ChangeReport
	}
	present, err := workspace.BranchTreePresent(task.WorkspaceRoot)
	if err != nil || present {
		return nil
	}
	recovered, err := b.releaseStoppedRuntime(ctx, task)
	if err != nil {
		workerWorkspaceLog.Warn("failed round's lost view is not settled", "job_id", task.ID, "error", err)
	}
	if recovered == nil {
		return nil
	}
	b.recordRecoveredChanges(ctx, task, recovered, result)
	return result.ChangeReport
}

// amendRecoveredChanges makes the recorded result of an ended round say that its changes went to the
// recovery folder when its workspace was removed.
func (b *BranchService) amendRecoveredChanges(ctx context.Context, task *api.WorkerTask, recovered *recovery.InterruptedWorkingRecord) error {
	return b.retryOnFullDisk(func() error {
		return b.store.amendResult(ctx, task.ID, func(result *api.WorkerResult) bool {
			if result.ChangeReport == nil {
				result.ChangeReport = &api.WorkerChangeReport{}
			}
			if result.ChangeReport.ChangesInRecoveryFolder {
				return false
			}
			b.recordRecoveredChanges(ctx, task, recovered, result)
			return true
		})
	})
}

// changesLeftWorkspace ends what results say about changes that are still in a workspace. The record holds
// them now, or without one a checkpoint does.
func (b *BranchService) changesLeftWorkspace(ctx context.Context, name string, record *recovery.InterruptedWorkingRecord) error {
	return b.endChangesInWorkspace(ctx, name, "", record)
}

// roundSaved ends it for the rounds up to one whose checkpoint holds everything its workspace held.
func (b *BranchService) roundSaved(ctx context.Context, task *api.WorkerTask) {
	if err := b.endChangesInWorkspace(context.WithoutCancel(ctx), workspaceName(task), task.ID, nil); err != nil {
		workerWorkspaceLog.Warn("earlier results still say that their changes are only in the workspace", "job_id", task.ID, "error", err)
	}
}

func (b *BranchService) endChangesInWorkspace(ctx context.Context, name, throughJob string, record *recovery.InterruptedWorkingRecord) error {
	jobs, err := b.store.queries.ListWorkerJobsWithChangesInWorkspace(ctx, db.ListWorkerJobsWithChangesInWorkspaceParams{Workspace: name, ThroughJob: throughJob})
	if err != nil {
		return fmt.Errorf("find results with changes in workspace %s: %w", name, err)
	}
	for _, id := range jobs {
		task, ok, err := b.store.readTask(ctx, id)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if err := b.retryOnFullDisk(func() error {
			return b.store.amendResult(ctx, id, func(result *api.WorkerResult) bool {
				if result.ChangeReport == nil || result.ChangeReport.ChangesInWorkspace != name {
					return false
				}
				result.ChangeReport.ChangesInWorkspace = ""
				b.recordRecoveredChanges(ctx, task, record, result)
				return true
			})
		}); err != nil {
			return err
		}
	}
	return nil
}

func workspaceName(task *api.WorkerTask) string {
	return filepath.Base(filepath.Clean(task.WorkspaceRoot))
}
