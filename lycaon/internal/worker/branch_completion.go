package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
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
			loaded.ClaimLease.ClaimToken = claimed.ClaimLease.ClaimToken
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

// settledCheckpoints names the checkpoints that hold the results of a job's worker.
func (b *BranchService) settledCheckpoints(ctx context.Context, jobID string) (workspace.SettledCheckpoint, error) {
	var held []string
	round, err := b.store.queries.GetWorkerRoundByJob(ctx, jobID)
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	if err == nil {
		rounds, err := b.store.queries.ListWorkerRounds(ctx, round.WorkerID)
		if err != nil {
			return nil, err
		}
		for _, r := range rounds {
			held = append(held, r.CheckpointID)
		}
	}
	return func(checkpointID string) bool { return slices.Contains(held, checkpointID) }, nil
}

// keptChanges is what became of the changes of a round that ended without delivering. The zero value
// says that its result has none to decide on.
type keptChanges struct {
	// checkpointID holds the round's changes under its result, which then waits for a decision.
	checkpointID string
	// unsaved is why no checkpoint could take the changes yet. The workspace stays, and
	// KeepEndedChanges tries again.
	unsaved error
	// recoveryRecord names the recovery record holding the stopped round's
	// files when its workspace was released without publishing a checkpoint.
	recoveryRecord string
}

func (k keptChanges) any() bool            { return k.checkpointID != "" || k.unsaved != nil }
func (k keptChanges) keepsWorkspace() bool { return k.unsaved != nil && k.checkpointID == "" }

// record states in a result why its changes are not saved or which recovery record holds them.
func (k keptChanges) record(result *api.WorkerResult) {
	if result == nil {
		return
	}
	if k.unsaved != nil {
		result.UnsavedChanges = k.unsaved.Error()
	} else if k.recoveryRecord != "" {
		result.UnsavedChanges = fmt.Sprintf("changes saved in recovery record %s", k.recoveryRecord)
	}
}

// keepChanges publishes the checkpoint of a write round that ends without delivering, so its changes
// stay under its result. As long as the branch still has a view to capture from, changes are
// captured fresh so edits made after an earlier checkpoint are never dropped. An already-published
// unsettled checkpoint stands in only when no view remains to capture from.
func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask) (keptChanges, error) {
	if task == nil || !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" ||
		strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return keptChanges{}, nil
	}
	if !workspace.BranchHasView(task.WorkspaceRoot) {
		// Nothing remains to capture from; reuse an unsettled checkpoint that
		// this round already published if one exists.
		settled, err := b.settledCheckpoints(ctx, task.ID)
		if err != nil {
			return keptChanges{}, err
		}
		checkpointID, err := workspace.UnsettledCheckpoint(task.WorkspaceRoot, task.ID, settled)
		if err != nil {
			workerWorkspaceLog.Warn("ended round's checkpoint could not be read", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", err)
			return keptChanges{unsaved: err}, nil
		}
		if checkpointID != "" {
			return keptChanges{checkpointID: checkpointID}, nil
		}
		kind, err := workspace.ReadBranchKind(task.WorkspaceRoot)
		if err != nil {
			workerWorkspaceLog.Warn("ended round's workspace kind could not be read", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", err)
			return keptChanges{unsaved: err}, nil
		}
		if kind.Mounted {
			if releaser, ok := b.stoppedBranchReleaser(); ok {
				released, relErr := releaser.MountedViewReleased(task.WorkspaceRoot)
				if relErr != nil {
					workerWorkspaceLog.Warn("ended round's mount release record could not be read", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", relErr)
					return keptChanges{unsaved: relErr}, nil
				}
				if released {
					// Positive proof that the mounted view was already released; its
					// unsealed changes were handled by recovery.
					return keptChanges{}, nil
				}
			}
			err := fmt.Errorf("mounted worker branch %s has no live view and is not recorded as released", task.WorkspaceRoot)
			workerWorkspaceLog.Warn("ended round's changes stay in its workspace", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", err)
			return keptChanges{unsaved: err}, nil
		}
		if kind.UsesCheckpoints {
			err := fmt.Errorf("worker branch %s has no view to capture through", task.WorkspaceRoot)
			workerWorkspaceLog.Warn("ended round's changes stay in its workspace", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", err)
			return keptChanges{unsaved: err}, nil
		}
	}
	if _, status, _, err := b.resolveWriteCompletionTarget(ctx, task, api.WorkerResult{}); err != nil || status != api.WorkerMergeStatusPending {
		return keptChanges{}, err
	}
	checkpointID, err := publishRound(ctx, task)
	if err != nil {
		workerWorkspaceLog.Warn("ended round's changes stay in its workspace: they could not be published", "job_id", task.ID, "workspace", task.WorkspaceRoot, "error", err)
	}
	return keptChanges{checkpointID: checkpointID, unsaved: err}, nil
}

// KeepEndedChanges publishes what an ended round left in a workspace that is opened again, when no
// checkpoint could take it at the end of the round. The last such round answers for the workspace,
// which holds the changes of the earlier ones too. Without success the round stays as it is.
func (b *BranchService) KeepEndedChanges(ctx context.Context, root string) error {
	jobID, err := b.store.lastRoundKeptInWorkspace(ctx, root)
	if err != nil || jobID == "" {
		return err
	}
	task, _, err := b.store.readTask(ctx, jobID)
	if task, err = jobstate.Readable(task, err); err != nil || task == nil || task.KeptWorkspace == "" {
		return err
	}
	kept, err := b.keepChanges(ctx, task)
	if err != nil || kept.unsaved != nil {
		return err
	}
	changed, err := b.store.settleKeptChanges(ctx, jobID, kept.checkpointID)
	if err == nil && changed {
		b.changes.byID(ctx, jobID)
	}
	return err
}

// KeepAllEndedChanges asks KeepEndedChanges for every workspace that has such changes. It runs at
// startup, once the views that an earlier process left can be opened again.
func (b *BranchService) KeepAllEndedChanges(ctx context.Context) error {
	rows, err := b.store.queries.ListWorkerJobsForBranchRetention(ctx)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{})
	var errs []error
	for _, row := range rows {
		relpath := db.StringFromNull(row.WorkspaceRelpath)
		if _, asked := seen[relpath]; asked || relpath == "" || db.StringFromNull(row.MergeStatus) != string(api.WorkerMergeStatusAborted) {
			continue
		}
		task, _, err := b.store.readTask(ctx, row.ID)
		if task, err = jobstate.Readable(task, err); err != nil {
			errs = append(errs, err)
			continue
		}
		if task != nil && task.KeptWorkspace != "" {
			seen[relpath] = struct{}{}
			errs = append(errs, b.KeepEndedChanges(ctx, task.WorkspaceRoot))
		}
	}
	return errors.Join(errs...)
}

// publishRound publishes what a round changed and returns the checkpoint that holds it. It is empty for
// a branch of an earlier format.
func publishRound(ctx context.Context, task *api.WorkerTask) (string, error) {
	checkpointID, err := workspace.PublishRoundCheckpoint(ctx, task.WorkspaceRoot, task.ID)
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
