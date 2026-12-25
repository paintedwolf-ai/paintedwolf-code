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

func (b *BranchService) resolveWriteCompletionTarget(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (*api.WorkerTask, api.WorkerMergeStatus, bool, error) {
	task := claimed
	if !task.EffectiveScope().IsWrite() {
		return task, "", false, nil
	}
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		loaded, ok, err := b.store.readTask(ctx, claimed.ID)
		if err != nil {
			return nil, "", false, err
		}
		if ok {
			loaded.ClaimToken = claimed.ClaimToken
			task = loaded
		}
	}
	layeredDiverges, layeredHandled := hasLayeredOverlayDivergence(ctx, task)
	switch {
	case api.WorkerSummaryStatus(strings.TrimSpace(result.Status)) == api.WorkerSummaryStatusNeedsDecision:
		return task, "", false, nil
	case layeredHandled && layeredDiverges:
		return task, api.WorkerMergeStatusPending, false, nil
	case layeredHandled:
		return task, api.WorkerMergeStatusAborted, true, nil
	case session.OverlayAwaitingPromote(ctx, task):
		return task, api.WorkerMergeStatusPending, false, nil
	case b.overlayDivergesFromProject(ctx, task):
		workerWorkspaceLog.Warn("write overlay retained despite empty baseline diff",
			"job_id", claimed.ID, "branch_root", strings.TrimSpace(task.WorkspaceRoot))
		return task, api.WorkerMergeStatusPending, false, nil
	default:
		return task, api.WorkerMergeStatusAborted, true, nil
	}
}

// keepChanges publishes the checkpoint of a write round that ends without delivering, so its changes
// stay under its result. The checkpoint is empty when nothing changed or nothing could be published;
// the round's workspace still has the changes then, and is compared before it is removed.
func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask) (string, error) {
	if task == nil || !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" ||
		strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return "", nil
	}
	if _, status, _, err := b.resolveWriteCompletionTarget(ctx, task, api.WorkerResult{}); err != nil || status != api.WorkerMergeStatusPending {
		return "", err
	}
	checkpointID, err := publishRound(ctx, task)
	if err != nil {
		workerWorkspaceLog.Warn("ended round's changes stay in its workspace: they could not be published", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", err)
	}
	return checkpointID, nil
}

// publishRound publishes what a round changed and returns the checkpoint that holds it. It is empty for
// a branch of an earlier format.
func publishRound(ctx context.Context, task *api.WorkerTask) (string, error) {
	checkpointID, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
	if err != nil || checkpointID == "" {
		return "", err
	}
	if err := session.MarkWorkspaceAtCheckpoint(task, checkpointID); err != nil {
		workerWorkspaceLog.Warn("failed to mark workspace at published checkpoint", "job_id", task.ID, "checkpoint_id", checkpointID, "error", err)
	}
	return checkpointID, nil
}

type branchCompletion struct {
	task         *api.WorkerTask
	mergeStatus  api.WorkerMergeStatus
	teardown     bool
	overlayPath  string
	checkpointID string
}

func (b *BranchService) prepareCompletion(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (branchCompletion, error) {
	task, mergeStatus, teardown, err := b.resolveWriteCompletionTarget(ctx, claimed, result)
	if err != nil {
		return branchCompletion{}, fmt.Errorf("read worker %s to keep its changes: %w", claimed.ID, err)
	}
	overlayPath, checkpointID := "", ""
	// Checkpoint-backed views publish directly; baseline-backed branches capture their delta.
	// A budget-exceeded overlay stays unsealed for review.
	if mergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		checkpointID, err = publishRound(ctx, task)
		if err != nil {
			return branchCompletion{}, fmt.Errorf("worker %s: publish checkpoint: %w", task.ID, err)
		}
		if checkpointID == "" && strings.TrimSpace(task.WorkspaceBaselinePath) != "" {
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
