package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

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
	CheckErr error
	observed bool
	gitOnly  bool
	changed  *api.ChangedPathSummary
	source   workercompletion.SourceRevision
	checkIDs []string
}

func (b *BranchService) inspectRound(ctx context.Context, task *api.WorkerTask, verify bool) RoundChanges {
	kind, err := roundWorkspaceKind(task)
	if err != nil {
		return RoundChanges{Err: err}
	}
	root := strings.TrimSpace(task.WorkspaceRoot)
	if root == "" || kind != api.WorkerWorkspaceKindOwnFolder {
		return RoundChanges{}
	}
	evidence := workspace.BranchEvidence{StateRoot: task.WorkspaceStateRoot, Baseline: task.WorkspaceBaselinePath}
	round, found, err := workerrecords.New(b.store.db).RoundByJob(ctx, task.ID)
	if err != nil {
		return RoundChanges{Err: err}
	}
	if found {
		uses, useErr := workspace.BranchUsesCheckpoints(root)
		legacy := task.WorkspaceBaselinePath != "" && ((useErr == nil && !uses) || errors.Is(useErr, os.ErrNotExist))
		if !legacy {
			evidence.StartCheckpointID, err = round.LiveStart()
			if err != nil {
				return RoundChanges{Err: err}
			}
		}
	}
	changes, err := workspace.InspectBranch(ctx, root, workspace.SettleBranch, evidence)
	if err != nil {
		return RoundChanges{Err: err}
	}
	result := RoundChanges{observed: true, gitOnly: changes.RefsChanged}
	if len(changes.Entries) != 0 {
		entries, err := session.WorkerChangedEntries(changes.Entries)
		if err != nil {
			return RoundChanges{Err: err}
		}
		summary, err := workercompletion.SummarizeChangedEntries(entries, workercompletion.SuggestedPaths(task))
		if err != nil {
			return RoundChanges{Err: err}
		}
		result.Paths, result.changed = changes.Paths(), &summary
	}
	// A plan can require a check even when this round made no edits.
	if verify && task.ParentSessionID != "" {
		b.mu.Lock()
		read := b.settledChecks
		b.mu.Unlock()
		if read != nil {
			result.source, result.checkIDs, result.CheckErr = read(ctx, task)
		}
	}
	return result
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
	kind, err := roundWorkspaceKind(task)
	if err != nil {
		return branchCompletion{}, err
	}
	changes := b.inspectRound(ctx, task, jobComplete)
	if kind != api.WorkerWorkspaceKindOwnFolder || !jobComplete {
		return branchCompletion{task: task, changes: changes}, nil
	}
	if changes.Err != nil {
		return branchCompletion{}, fmt.Errorf("worker %s: inspect changes: %w", task.ID, changes.Err)
	}
	if len(changes.Paths) == 0 && !changes.gitOnly {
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
		settled, err := b.settledCheckpoints(ctx, task.ProjectID, task.ParentSessionID)
		if err != nil {
			return branchCompletion{}, fmt.Errorf("worker %s: read settled checkpoints: %w", task.ID, err)
		}
		checkpointID, err = workspace.PublishBranchCheckpoint(ctx, task.WorkspaceStateRoot, task.WorkspaceRoot, settled)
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
	changes          RoundChanges
	checkpointID     string
	unsaved          error
	notice           *api.WorkerFailure
	held             bool
	inRecoveryFolder bool
	inWorkspace      string
}

func (k keptChanges) any() bool { return k.checkpointID != "" || k.unsaved != nil || k.held }

// KeptCheckpoint records a checkpoint kept by a failed or canceled round.
func KeptCheckpoint(id string) keptChanges { return keptChanges{checkpointID: id} }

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

func roundWorkspaceKind(task *api.WorkerTask) (api.WorkerWorkspaceKind, error) {
	kind := workerrecords.WorkspaceKindOf(task)
	if kind == api.WorkerWorkspaceKindUnreadable {
		return kind, fmt.Errorf("worker %s: workspace kind is unreadable", task.ID)
	}
	return kind, nil
}

func needsRoundInspection(task *api.WorkerTask) (bool, error) {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return false, nil
	}
	kind, err := roundWorkspaceKind(task)
	if err != nil {
		return false, err
	}
	return kind == api.WorkerWorkspaceKindOwnFolder && strings.TrimSpace(task.WorkspaceOverlayPath) == "", nil
}

func holdUnreadableRound(err error) keptChanges {
	return keptChanges{changes: RoundChanges{Err: err}, unsaved: err, held: true}
}

func (b *BranchService) keepChanges(ctx context.Context, task *api.WorkerTask, verify bool) keptChanges {
	if strings.TrimSpace(task.WorkspaceRoot) == "" {
		return keptChanges{}
	}
	inspect, err := needsRoundInspection(task)
	if err != nil {
		return holdUnreadableRound(err)
	}
	if inspect {
		changes := b.inspectRound(ctx, task, verify)
		if changes.Err != nil {
			workerWorkspaceLog.Warn("keeping unverified branch", "job_id", task.ID, "error", changes.Err)
			return keptChanges{changes: changes, unsaved: changes.Err}
		}
		if len(changes.Paths) == 0 && !changes.gitOnly {
			return keptChanges{changes: changes, held: b.keepWorkspace(ctx, task)}
		}
		if !task.EffectiveScope().IsWrite() {
			// Read-only isolated jobs never publish a landing checkpoint or become pending;
			// keep the folder on disk and record the observed changes.
			return keptChanges{changes: changes, held: true}
		}
		settled, settledErr := b.settledCheckpoints(ctx, task.ProjectID, task.ParentSessionID)
		var id string
		if settledErr != nil {
			err = settledErr
		} else {
			id, err = workspace.PublishBranchCheckpoint(ctx, task.WorkspaceStateRoot, task.WorkspaceRoot, settled)
		}
		if err == nil && id == "" {
			err = fmt.Errorf("worker %s has changes without a checkpoint publisher", task.ID)
		}
		if err != nil {
			workerWorkspaceLog.Warn("ended round kept its branch without a checkpoint", "job_id", task.ID, "error", err)
		}
		kept := KeptCheckpoint(id)
		kept.changes = changes
		kept.unsaved = err
		return kept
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
