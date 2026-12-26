package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// RoundChanges carries the evidence used to settle a round to its criteria evaluation.
type RoundChanges struct {
	Paths []string
	Err   error
}

func inspectRound(ctx context.Context, task *api.WorkerTask) RoundChanges {
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" || !task.EffectiveScope().IsWrite() {
		return RoundChanges{}
	}
	layout, err := workspace.LoadBranchLayout(root)
	if err != nil {
		return RoundChanges{Err: err}
	}
	paths, handled, err := workspace.InspectSettlingBranch(ctx, root)
	if err == nil && !handled {
		paths, err = session.InspectBaselineChanges(ctx, task, layout.Roots)
	}
	return RoundChanges{Paths: paths, Err: err}
}

type branchCompletion struct {
	changes      RoundChanges
	task         *api.WorkerTask
	mergeStatus  api.WorkerMergeStatus
	teardown     bool
	overlayPath  string
	checkpointID string
}

func (b *BranchService) prepareCompletion(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (branchCompletion, error) {
	task, err := b.settlementTask(ctx, claimed)
	if err != nil {
		return branchCompletion{}, err
	}
	changes := inspectRound(ctx, task)
	if !task.EffectiveScope().IsWrite() || api.WorkerSummaryStatus(strings.TrimSpace(result.Status)) == api.WorkerSummaryStatusNeedsDecision {
		return branchCompletion{task: task, changes: changes}, nil
	}
	if changes.Err != nil {
		return branchCompletion{}, fmt.Errorf("worker %s: inspect changes: %w", task.ID, changes.Err)
	}
	if len(changes.Paths) == 0 {
		return branchCompletion{
			task: task, changes: changes, mergeStatus: api.WorkerMergeStatusAborted,
			teardown: !b.keepWorkspace(ctx, task),
		}, nil
	}
	overlayPath, checkpointID := "", ""
	// Checkpoint-backed views publish directly; baseline-backed branches capture their delta.
	// A budget-exceeded overlay stays unsealed for review.
	if strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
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
	return branchCompletion{task: task, changes: changes, mergeStatus: api.WorkerMergeStatusPending, overlayPath: overlayPath, checkpointID: checkpointID}, nil
}

// Only a published checkpoint makes changes pending. Unsaved work and
// shared lanes keep their folder without offering it for promotion.
type keptChanges struct {
	changes      RoundChanges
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
	if held || task.WorkspaceRoot == "" {
		return held
	}
	// A disconnected project may leave the branch as the only accessible copy.
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	if err != nil {
		return true
	}
	for _, root := range roots {
		dir, err := os.OpenRoot(root.Path)
		if err != nil {
			return true
		}
		_ = dir.Close()
	}
	return false
}

func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask) keptChanges {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}
	}
	if task.EffectiveScope().IsWrite() && strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		changes := inspectRound(ctx, task)
		if changes.Err != nil {
			workerWorkspaceLog.Warn("keeping unverified branch", "job_id", task.ID, "error", changes.Err)
			return keptChanges{changes: changes, unsaved: changes.Err}
		}
		if len(changes.Paths) != 0 {
			id, err := publishRound(ctx, task)
			if err == nil && id == "" {
				err = fmt.Errorf("worker %s has changes without a checkpoint publisher", task.ID)
			}
			if err != nil {
				workerWorkspaceLog.Warn("ended round kept its branch without a checkpoint", "job_id", task.ID, "error", err)
			}
			return keptChanges{changes: changes, checkpointID: id, unsaved: err}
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
	if err := session.MarkWorkspaceAtCheckpoint(ctx, task, id); err != nil {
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
