package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

func (b *BranchService) resolveWriteCompletionTarget(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult, settled workspace.SettledCheckpoint) (*api.WorkerTask, api.WorkerMergeStatus, bool, error) {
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
	layeredDiverges, hasPrevCP, layeredHandled := hasLayeredOverlayDivergence(ctx, task, settled)
	switch {
	case api.WorkerSummaryStatus(strings.TrimSpace(result.Status)) == api.WorkerSummaryStatusNeedsDecision:
		return task, "", false, nil
	case layeredHandled && layeredDiverges:
		return task, api.WorkerMergeStatusPending, false, nil
	case layeredHandled:
		return task, api.WorkerMergeStatusAborted, !hasPrevCP, nil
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

// settledCheckpoints names the checkpoints that hold the results of a job's worker. The record of a
// settled round is the only place that says so.
func (b *BranchService) settledCheckpoints(ctx context.Context, jobID string) (workspace.SettledCheckpoint, error) {
	var held []string
	round, err := b.store.queries.GetWorkerRoundByJob(ctx, jobID)
	switch {
	case db.IsNoRows(err):
	case err != nil:
		return nil, err
	default:
		rounds, err := b.store.queries.ListWorkerRounds(ctx, round.WorkerID)
		if err != nil {
			return nil, err
		}
		for _, r := range rounds {
			if r.CheckpointID != "" {
				held = append(held, r.CheckpointID)
			}
		}
	}
	return func(checkpointID string) bool { return slices.Contains(held, checkpointID) }, nil
}

// keptChanges is what became of the changes of a round that ended without delivering.
type keptChanges struct {
	// checkpointID holds the round's changes under its result.
	checkpointID string
	// stay says that the round has changes no checkpoint is known to hold, for its report. Whether its workspace
	// may go is decided when it is removed.
	stay bool
}

// keepChanges publishes the checkpoint of a write round that ends without delivering, so its changes
// stay under its result. The round's view must still be held.
func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask) (keptChanges, error) {
	kept, err := b.publishEndedRound(ctx, task)
	if err != nil {
		return leaveUnderDamagedRecord(task.ID, err)
	}
	return kept, nil
}

// leaveUnderDamagedRecord leaves the changes of an ended round in its workspace when a record needed to
// publish them is damaged. It would be as damaged on the next try, so the round ends without it.
func leaveUnderDamagedRecord(jobID string, err error) (keptChanges, error) {
	if !recovery.DamagedRecord(err) {
		return keptChanges{}, err
	}
	workerWorkspaceLog.Warn("ended round's changes stay in its workspace: its records are damaged", "job_id", jobID, "error", err)
	return keptChanges{stay: true}, nil
}

func (b *BranchService) publishEndedRound(ctx context.Context, task *api.WorkerTask) (keptChanges, error) {
	if task == nil || !task.EffectiveScope().IsWrite() || strings.TrimSpace(task.WorkspaceRoot) == "" ||
		strings.TrimSpace(task.WorkspaceOverlayPath) != "" {
		return keptChanges{}, nil
	}
	settled, err := b.settledCheckpoints(ctx, task.ID)
	if err != nil {
		return keptChanges{}, err
	}
	present, err := workspace.BranchTreePresent(task.WorkspaceRoot)
	if err != nil {
		return keptChanges{}, err
	}
	if !present {
		// The view is gone. Only an earlier attempt can have published this round.
		checkpointID, err := workspace.UnsettledCheckpoint(task.WorkspaceRoot, settled)
		if err != nil {
			workerWorkspaceLog.Warn("ended round's checkpoint could not be read", "job_id", task.ID, "error", err)
		}
		return keptChanges{checkpointID: checkpointID, stay: err != nil}, nil
	}
	if ws := b.workspaces(); ws != nil && !ws.HoldSpaceReserve() {
		// Even asking what changed copies files into the view, and ending the round needs that room.
		return keptChanges{stay: true}, nil
	}
	if _, status, _, err := b.resolveWriteCompletionTarget(ctx, task, api.WorkerResult{}, settled); err != nil || status != api.WorkerMergeStatusPending {
		return keptChanges{}, err
	}
	checkpointID, err := b.publishRound(ctx, task, settled)
	if err != nil {
		workerWorkspaceLog.Warn("ended round's changes could not be published", "job_id", task.ID, "error", err)
	}
	return keptChanges{checkpointID: checkpointID, stay: checkpointID == ""}, nil
}

// publishRound publishes what a round changed and returns the checkpoint that holds it. It is empty
// for a branch of an earlier format.
func (b *BranchService) publishRound(ctx context.Context, task *api.WorkerTask, settled workspace.SettledCheckpoint) (string, error) {
	checkpointID, err := workspace.PublishRoundCheckpoint(ctx, task.WorkspaceRoot, settled)
	if err != nil || checkpointID == "" {
		return "", err
	}
	if err := session.MarkWorkspaceAtCheckpoint(task, checkpointID); err != nil {
		workerWorkspaceLog.Warn("failed to mark workspace at published checkpoint", "job_id", task.ID, "checkpoint_id", checkpointID, "error", err)
	}
	return checkpointID, nil
}

// recordStoppedChanges makes a stopped round's report list what that round changed: the entries of
// its own checkpoint, or everything its workspace holds when no checkpoint could take them.
func (b *BranchService) recordStoppedChanges(ctx context.Context, task *api.WorkerTask, kept keptChanges, result *api.WorkerResult) {
	if result == nil || result.ChangeReport == nil || strings.TrimSpace(task.WorkspaceRoot) == "" {
		return
	}
	defer restateChanges(result, cancellationChanges(*result.ChangeReport))
	var entries []workercompletion.ChangedEntry
	present, err := workspace.BranchTreePresent(task.WorkspaceRoot)
	switch {
	case err != nil:
	case kept.checkpointID == "" && !present:
	case kept.stay:
		entries, err = session.LiveOverlayChangedEntries(ctx, task, b.rootRefs(ctx, task))
	case kept.checkpointID != "":
		entries, err = session.InspectOverlayChangedEntries(ctx, task, b.rootRefs(ctx, task), kept.checkpointID)
	default:
		hasChanges, _, handled, cErr := workspace.HasBranchChangesSinceCheckpoint(ctx, task.WorkspaceRoot, nil)
		if cErr != nil || !handled || hasChanges {
			return
		}
	}
	if err != nil {
		workerWorkspaceLog.Warn("ended round's report kept the workspace comparison", "job_id", task.ID, "checkpoint_id", kept.checkpointID, "error", err)
	} else {
		setReportedChanges(task, result, entries)
	}
	// Changes that cannot be read are still there.
	result.ChangeReport.WorkspaceDirty = result.ChangeReport.WorkspaceDirty || kept.stay || err != nil
	if kept.stay {
		result.ChangeReport.ChangesInWorkspace = workspaceName(task.WorkspaceRoot)
	}
}

// recordRecoveredChanges makes the report say that changes went to the recovery folder. The record
// names them when the workspace could not.
func (b *BranchService) recordRecoveredChanges(ctx context.Context, task *api.WorkerTask, recovered *recovery.InterruptedWorkingRecord, result *api.WorkerResult) {
	if recovered == nil || result == nil || result.ChangeReport == nil {
		return
	}
	defer restateChanges(result, cancellationChanges(*result.ChangeReport))
	if len(result.ChangeReport.ChangedPaths) == 0 {
		roots := b.rootRefs(ctx, task)
		var entries []workercompletion.ChangedEntry
		for _, path := range recovered.AffectedPaths {
			if rel := session.QualifyCheckpointPath(path, roots); rel != "" {
				entries = append(entries, workercompletion.ChangedEntry{Path: rel, Kind: workercompletion.ChangedEntryKindFile})
			}
		}
		setReportedChanges(task, result, entries)
	}
	result.ChangeReport.WorkspaceDirty = true
	result.ChangeReport.ChangesInRecoveryFolder, result.ChangeReport.ChangesInWorkspace = true, ""
}

// restateChanges makes the summary say what the report says now, in place of what it said before.
func restateChanges(result *api.WorkerResult, before string) {
	result.Summary = strings.Replace(result.Summary, before, cancellationChanges(*result.ChangeReport), 1)
}

func setReportedChanges(task *api.WorkerTask, result *api.WorkerResult, entries []workercompletion.ChangedEntry) {
	proof, err := workercompletion.BuildWorkerCompletionProofWithEntries(nil, entries, reportedPaths(task), workercompletion.SourceRevision{})
	if err != nil {
		workerWorkspaceLog.Warn("stopped round's report has no change summary", "job_id", task.ID, "error", err)
	}
	result.ChangeReport.ChangedPaths = proof.ChangedPaths
	result.ChangeReport.Changed = proof.Changed
	result.ChangeReport.WorkspaceDirty = len(proof.ChangedPaths) > 0
}

type branchCompletion struct {
	task         *api.WorkerTask
	mergeStatus  api.WorkerMergeStatus
	teardown     bool
	overlayPath  string
	checkpointID string
}

func (b *BranchService) prepareCompletion(ctx context.Context, claimed *api.WorkerTask, result api.WorkerResult) (branchCompletion, error) {
	settled, err := b.settledCheckpoints(ctx, claimed.ID)
	if err != nil {
		return branchCompletion{}, err
	}
	task, mergeStatus, teardown, err := b.resolveWriteCompletionTarget(ctx, claimed, result, settled)
	if err != nil {
		return branchCompletion{}, fmt.Errorf("read worker %s to keep its changes: %w", claimed.ID, err)
	}
	overlayPath, checkpointID := "", ""
	// Checkpoint-backed views publish directly; baseline-backed branches capture their delta.
	// A budget-exceeded overlay stays unsealed for review.
	if mergeStatus == api.WorkerMergeStatusPending && strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		checkpointID, err = b.publishRound(ctx, task, settled)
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
