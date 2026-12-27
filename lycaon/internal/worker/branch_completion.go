package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// RoundChanges is the final inspection for both the report and the round criteria.
// An observed empty folder is distinct from a job without a survey.
type RoundChanges struct {
	Paths    []string
	Err      error
	observed bool
	changed  *api.ChangedPathSummary
	source   workercompletion.SourceRevision
}

func (b *BranchService) inspectRound(ctx context.Context, task *api.WorkerTask, verify bool) RoundChanges {
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" || !ownsMutableWorkspace(task) {
		return RoundChanges{}
	}
	evidence := workspace.BranchEvidence{StateRoot: task.WorkspaceStateRoot, Baseline: task.WorkspaceBaselinePath}
	round, found, err := workerrecords.New(b.store.db).RoundByJob(ctx, task.ID)
	if err != nil {
		return RoundChanges{Err: err}
	}
	if found {
		evidence.StartCheckpointID, err = round.LiveStart()
		if err != nil {
			return RoundChanges{Err: err}
		}
	}
	changes, err := workspace.InspectBranch(ctx, root, workspace.SettleBranch, evidence)
	if err != nil {
		return RoundChanges{Err: err}
	}
	if len(changes.Entries) == 0 {
		return RoundChanges{observed: true}
	}
	entries, err := session.WorkerChangedEntries(changes.Entries)
	if err != nil {
		return RoundChanges{Err: err}
	}
	summary, err := workercompletion.SummarizeChangedEntries(entries, taskSuggestedPaths(task))
	if err != nil {
		return RoundChanges{Err: err}
	}
	result := RoundChanges{Paths: changes.Paths(), observed: true, changed: &summary}
	if verify && task.ParentSessionID != "" {
		result.source = b.roundSource(ctx, root)
	}
	return result
}

func (b *BranchService) roundSource(ctx context.Context, root string) workercompletion.SourceRevision {
	b.mu.Lock()
	read := b.settledRevision
	b.mu.Unlock()
	if read == nil {
		return workercompletion.SourceRevision{}
	}
	// A watcher without an ordering barrier requires a confirming survey.
	// Leave the rest of the terminal deadline for saving the worker's data.
	budget := workerOutcomeDeliveryLimit / 4
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)/4)
	}
	probe, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	revision, digest := read(probe, root)
	if probe.Err() != nil || revision == "" || digest == "" {
		return workercompletion.SourceRevision{}
	}
	return workercompletion.SourceRevision{Revision: revision, RootDigest: digest}
}

type branchCompletion struct {
	changes      RoundChanges
	task         *api.WorkerTask
	mergeStatus  api.WorkerMergeStatus
	teardown     bool
	overlayPath  string
	checkpointID string
}

func (b *BranchService) prepareCompletion(ctx context.Context, claimed *api.WorkerTask, jobComplete bool) (branchCompletion, error) {
	task, err := b.settlementTask(ctx, claimed)
	if err != nil {
		return branchCompletion{}, err
	}
	changes := b.inspectRound(ctx, task, jobComplete)
	if !ownsMutableWorkspace(task) || !jobComplete {
		return branchCompletion{task: task, changes: changes}, nil
	}
	if changes.Err != nil {
		return branchCompletion{}, fmt.Errorf("worker %s: inspect changes: %w", task.ID, changes.Err)
	}
	if len(changes.Paths) == 0 {
		mergeStatus := api.WorkerMergeStatusAborted
		if !task.EffectiveScope().IsWrite() {
			mergeStatus = ""
		}
		return branchCompletion{
			task: task, changes: changes, mergeStatus: mergeStatus,
			teardown: !b.keepWorkspace(ctx, task),
		}, nil
	}
	if !task.EffectiveScope().IsWrite() {
		// A read-only isolated job cannot be landed or rejected: keep the folder
		// on disk with the dirty change report, with no merge status or checkpoint.
		return branchCompletion{task: task, changes: changes}, nil
	}
	overlayPath, checkpointID := "", ""
	// Checkpoint-backed views publish directly; baseline-backed branches capture their delta.
	// A budget-exceeded overlay stays unsealed for review.
	if strings.TrimSpace(task.WorkspaceOverlayPath) == "" {
		checkpointID, err = workspace.PublishBranchCheckpoint(ctx, task.WorkspaceStateRoot, task.WorkspaceRoot)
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
	notice       *api.WorkerFailure
	held         bool
}

func (k keptChanges) any() bool { return k.checkpointID != "" || k.unsaved != nil || k.held }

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
	return projectDisconnected(task.WorkspaceRoot)
}

func projectDisconnected(root string) bool {
	// A disconnected project may leave the branch as the only accessible copy.
	roots, err := workspace.LoadBranchRoots(root)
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

func needsRoundInspection(task *api.WorkerTask) bool {
	return ownsMutableWorkspace(task) && strings.TrimSpace(task.WorkspaceRoot) != "" && strings.TrimSpace(task.WorkspaceOverlayPath) == ""
}

func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask, verify bool) keptChanges {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}
	}
	if needsRoundInspection(task) {
		changes := b.inspectRound(ctx, task, verify)
		if changes.Err != nil {
			workerWorkspaceLog.Warn("keeping unverified branch", "job_id", task.ID, "error", changes.Err)
			return keptChanges{changes: changes, unsaved: changes.Err}
		}
		if len(changes.Paths) == 0 {
			return keptChanges{changes: changes, held: b.keepWorkspace(ctx, task)}
		}
		if !task.EffectiveScope().IsWrite() {
			// Read-only isolated jobs never publish a landing checkpoint or become pending;
			// keep the folder on disk and record the observed changes.
			return keptChanges{changes: changes, held: true}
		}
		id, err := workspace.PublishBranchCheckpoint(ctx, task.WorkspaceStateRoot, task.WorkspaceRoot)
		if err == nil && id == "" {
			err = fmt.Errorf("worker %s has changes without a checkpoint publisher", task.ID)
		}
		if err != nil {
			workerWorkspaceLog.Warn("ended round kept its branch without a checkpoint", "job_id", task.ID, "error", err)
		}
		return keptChanges{changes: changes, checkpointID: id, unsaved: err}
	}
	return keptChanges{held: b.keepWorkspace(ctx, task)}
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
