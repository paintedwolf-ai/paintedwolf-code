package worker

import (
	"context"
	"errors"
	"strings"
	"syscall"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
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

func stoppableTaskView(task *jobstate.StoppableTask) *api.WorkerTask {
	if task == nil {
		return nil
	}
	return &api.WorkerTask{
		ID:                    task.ID,
		ProjectID:             task.ProjectID,
		ParentSessionID:       task.ParentSessionID,
		ChildSessionID:        task.ChildSessionID,
		AgentType:             task.AgentType,
		WorkflowRunID:         task.WorkflowRunID,
		WorkflowPhase:         task.WorkflowPhase,
		WorkflowWorkID:        task.WorkflowWorkID,
		WorkerRecordID:        task.WorkerRecordID,
		ExecutionTarget:       task.ExecutionTarget,
		Status:                task.Status,
		ClaimedBy:             task.ClaimedBy,
		ClaimToken:            task.ClaimToken,
		Attempt:               task.Attempt,
		WorkspacePath:         task.WorkspacePath,
		WorkspaceRootID:       task.WorkspaceRootID,
		WorkspaceRoot:         task.WorkspaceRoot,
		WorkspaceBaselinePath: task.WorkspaceBaselinePath,
		WorkspaceOverlayPath:  task.WorkspaceOverlayPath,
		OverlayID:             task.OverlayID,
		Files:                 task.Files,
		Result:                task.Result,
		Error:                 task.Error,
	}
}

func (b *BranchService) keepStoppedChangesForStop(ctx context.Context, task *jobstate.StoppableTask) (keptChanges, error) {
	if task == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}, nil
	}
	if ws := b.workspaces(); ws != nil {
		if err := ws.EndBranchWriters(ctx, task.WorkspaceRoot); err != nil {
			return keptChanges{}, err
		}
	}
	return b.keepChanges(ctx, stoppableTaskView(task))
}

func (b *BranchService) recordStoppedChangesForStop(ctx context.Context, task *jobstate.StoppableTask, kept keptChanges, result *api.WorkerResult) {
	b.recordStoppedChanges(ctx, stoppableTaskView(task), kept, result)
}

func (b *BranchService) recordRecoveredChangesForStop(ctx context.Context, task *jobstate.StoppableTask, recovered *recovery.InterruptedWorkingRecord, result *api.WorkerResult) {
	b.recordRecoveredChanges(ctx, stoppableTaskView(task), recovered, result)
}

func (b *BranchService) releaseStoppedRuntimeForStop(ctx context.Context, task *jobstate.StoppableTask) (*recovery.InterruptedWorkingRecord, error) {
	return b.releaseStoppedRuntime(ctx, stoppableTaskView(task))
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
	if kept.checkpointID != "" || strings.TrimSpace(task.WorkspaceRoot) == "" {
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
