package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *BranchService) resolveWriteCompletionTarget(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (*api.WorkerTask, api.WorkerMergeStatus, bool) {
	task := claimed
	if !task.EffectiveScope().IsWrite() {
		return task, "", false
	}
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		if loaded, ok := b.store.getTask(ctx, claimed.ID); ok && loaded != nil {
			loaded.ClaimToken = claimed.ClaimToken
			task = loaded
		}
	}
	layeredDiverges, hasPrevCP, layeredHandled := hasLayeredOverlayDivergence(ctx, task)
	switch {
	case api.WorkerSummaryStatus(strings.TrimSpace(result.Status)) == api.WorkerSummaryStatusNeedsDecision:
		return task, "", false
	case layeredHandled && layeredDiverges:
		return task, api.WorkerMergeStatusPending, false
	case layeredHandled:
		return task, api.WorkerMergeStatusAborted, !hasPrevCP
	case session.OverlayAwaitingPromote(ctx, task):
		return task, api.WorkerMergeStatusPending, false
	case b.overlayDivergesFromProject(ctx, task):
		workerWorkspaceLog.Warn("write overlay retained despite empty baseline diff",
			"job_id", claimed.ID, "branch_root", strings.TrimSpace(task.WorkspaceRoot))
		return task, api.WorkerMergeStatusPending, false
	default:
		return task, api.WorkerMergeStatusAborted, true
	}
}

// keptCheckpoint publishes the checkpoint of a write round that ends
// without delivering, so its changes stay under its result.
func (b *BranchService) keptCheckpoint(ctx context.Context, task *api.WorkerTask) string {
	if task == nil || !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" ||
		strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return ""
	}
	if _, status, _ := b.resolveWriteCompletionTarget(ctx, task, api.WorkerResult{}); status != api.WorkerMergeStatusPending {
		return ""
	}
	published, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
	if err != nil {
		workerWorkspaceLog.Warn("ended round kept its branch without a checkpoint", "job_id", task.ID, "error", err)
		return ""
	}
	if !published {
		return ""
	}
	_, checkpointID, _ := workspace.BranchCheckpoint(task.WorkspaceRoot)
	if checkpointID != "" {
		if err := session.MarkWorkspaceAtCheckpoint(task, checkpointID); err != nil {
			workerWorkspaceLog.Warn("failed to mark workspace at kept checkpoint", "job_id", task.ID, "checkpoint_id", checkpointID, "error", err)
		}
	}
	return checkpointID
}

// recordStoppedChanges makes a stopped round's report list the files that round
// changed. Its workspace also holds the worker's earlier unlanded files.
func (b *BranchService) recordStoppedChanges(ctx context.Context, task *api.WorkerTask, kept string, result *api.WorkerResult) {
	if result == nil || result.ChangeReport == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return
	}
	var changed []string
	if kept == "" {
		hasChanges, _, handled, err := workspace.HasBranchChangesSinceCheckpoint(ctx, task.WorkspaceRoot)
		if err != nil || !handled || hasChanges {
			return
		}
	} else {
		var err error
		if changed, err = session.CheckpointChangedPaths(task, b.rootRefs(ctx, task), kept); err != nil {
			workerWorkspaceLog.Warn("stopped round's report kept the workspace comparison", "job_id", task.ID, "checkpoint_id", kept, "error", err)
			return
		}
	}
	before := cancellationChanges(*result.ChangeReport)
	result.ChangeReport.ChangedPaths = changed
	result.ChangeReport.WorkspaceDirty = len(changed) > 0
	result.Summary = strings.Replace(result.Summary, before, cancellationChanges(*result.ChangeReport), 1)
}

type branchCompletion struct {
	task         *api.WorkerTask
	mergeStatus  api.WorkerMergeStatus
	teardown     bool
	overlayPath  string
	checkpointID string
}

func (b *BranchService) prepareCompletion(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (branchCompletion, error) {
	task, mergeStatus, teardown := b.resolveWriteCompletionTarget(ctx, claimed, result)
	overlayPath, checkpointID := "", ""
	// Checkpoint-backed views publish directly; baseline-backed branches capture their delta.
	// A budget-exceeded overlay stays unsealed for review.
	if mergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		published, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
		if err != nil {
			return branchCompletion{}, fmt.Errorf("worker %s: publish checkpoint: %w", task.ID, err)
		}
		if published {
			_, checkpointID, _ = workspace.BranchCheckpoint(task.WorkspaceRoot)
			if checkpointID != "" {
				if err := session.MarkWorkspaceAtCheckpoint(task, checkpointID); err != nil {
					workerWorkspaceLog.Warn("failed to mark workspace at published checkpoint", "job_id", task.ID, "checkpoint_id", checkpointID, "error", err)
				}
			}
		}
		if !published && strings.TrimSpace(task.WorkspaceBaselinePath) != "" {
			captured, err := b.captureOverlay(ctx, task)
			if err != nil {
				if errors.Is(err, workspacebaseline.ErrOverlayBudgetExceeded) {
					workerWorkspaceLog.Warn("write overlay exceeds budget; leaving unsealed for review",
						"job_id", task.ID, "error", err)
				} else {
					return branchCompletion{}, err
				}
			} else {
				overlayPath = captured
			}
		}
	}
	return branchCompletion{task: task, mergeStatus: mergeStatus, teardown: teardown, overlayPath: overlayPath, checkpointID: checkpointID}, nil
}
