package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Only a published checkpoint makes changes pending. Unsaved work and
// shared lanes keep their folder without offering it for promotion.
type keptChanges struct {
	checkpointID string
	unsaved      error
	held         bool
}

func (k keptChanges) any() bool { return k.checkpointID != "" || k.unsaved != nil || k.held }

func (k keptChanges) keepWorkspace() int64 {
	if k.any() {
		return 1
	}
	return 0
}

// Decide before settlement, while both the job reference and the folder
// are still intact. The same decision governs the row and the files.
func (b *BranchService) keepWorkspace(ctx context.Context, task *api.WorkerTask) bool {
	b.mu.Lock()
	lanes := b.lanes
	b.mu.Unlock()
	held, err := lanes.Holds(ctx, task)
	if err != nil {
		workerWorkspaceLog.Warn("keeping workspace because its round could not be read", "job_id", task.ID, "error", err)
		return true
	}
	return held
}

func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask) keptChanges {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}
	}
	if task.EffectiveScope().IsWrite() && strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		status, _, err := b.resolveWriteCompletionTarget(ctx, task, api.WorkerResult{})
		if err != nil {
			workerWorkspaceLog.Warn("keeping unverified branch", "job_id", task.ID, "error", err)
			return keptChanges{unsaved: err}
		}
		if status == api.WorkerMergeStatusPending {
			id, err := publishRound(ctx, task)
			if err == nil && id == "" {
				err = fmt.Errorf("worker %s has changes without a checkpoint publisher", task.ID)
			}
			if err != nil {
				workerWorkspaceLog.Warn("ended round kept its branch without a checkpoint", "job_id", task.ID, "error", err)
			}
			return keptChanges{checkpointID: id, unsaved: err}
		}
	}
	return keptChanges{held: b.keepWorkspace(ctx, task)}
}

func publishRound(ctx context.Context, task *api.WorkerTask) (string, error) {
	published, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceRoot)
	if err != nil || !published {
		return "", err
	}
	_, id, ok := workspace.BranchCheckpoint(task.WorkspaceRoot)
	if !ok {
		return "", fmt.Errorf("worker %s: published checkpoint unavailable", task.ID)
	}
	if err := session.MarkWorkspaceAtCheckpoint(task, id); err != nil {
		workerWorkspaceLog.Warn("failed to mark workspace at published checkpoint", "job_id", task.ID, "checkpoint_id", id, "error", err)
	}
	return id, nil
}

func (b *BranchService) settlementTask(ctx context.Context, claimed *api.WorkerTask) (*api.WorkerTask, error) {
	if strings.TrimSpace(claimed.WorkspaceRoot) != "" {
		return claimed, nil
	}
	task, ok, err := b.store.readTask(ctx, claimed.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("job not found: %s", claimed.ID)
	}
	task.ClaimToken = claimed.ClaimToken
	return task, nil
}
