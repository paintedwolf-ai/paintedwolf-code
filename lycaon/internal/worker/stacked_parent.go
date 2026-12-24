package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// ErrNotStored reports open changes that no checkpoint holds.
var ErrNotStored = errors.New("the result's changes are not stored")

// StoredCheckpoint names the checkpoint that stores a job's changes, and
// records it on the job's round.
func (b *BranchService) StoredCheckpoint(ctx context.Context, jobID string) (string, error) {
	task, ok := b.store.getTask(ctx, jobID)
	if !ok || task == nil {
		return "", fmt.Errorf("%w: job %s", ErrNotStored, jobID)
	}
	return b.resultCheckpoint(ctx, task, b.rootRefs(ctx, task))
}

// stackedParentCheckpoint names the immutable checkpoint a stacked worker starts from. A worker whose
// base already landed, or that has no base, starts from the live project. A parent still producing
// its result has nothing immutable to stack on: its working tree is never a source.
func (b *BranchService) stackedParentCheckpoint(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef) (string, error) {
	if task == nil {
		return "", fmt.Errorf("worker task required")
	}
	baseID := strings.TrimSpace(task.EffectiveScope().BaseOverlayID)
	if baseID == "" {
		return "", nil
	}
	base, ok := b.store.getTask(ctx, baseID)
	if !ok || base == nil {
		return "", fmt.Errorf("base overlay %q is unavailable", baseID)
	}
	if base.ID == task.ID || base.ProjectID != task.ProjectID || base.ParentSessionID != task.ParentSessionID {
		return "", fmt.Errorf("base overlay %q does not belong to this worker lineage", baseID)
	}
	switch base.MergeStatus {
	case api.WorkerMergeStatusMerged:
		return "", nil
	case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned, api.WorkerMergeStatusAborted:
		return "", fmt.Errorf("base overlay %q is %s", baseID, base.MergeStatus)
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing:
	}
	if !base.EffectiveScope().IsWrite() {
		return "", fmt.Errorf("base overlay %q has no complete branch", baseID)
	}
	return b.resultCheckpoint(ctx, base, roots)
}

// resultCheckpoint names the checkpoint that stores a result, making it when
// the changes are a sealed overlay.
func (b *BranchService) resultCheckpoint(ctx context.Context, result *api.WorkerTask, roots []projectroot.RootRef) (string, error) {
	round, err := b.store.queries.GetWorkerRoundByJob(ctx, result.ID)
	if err != nil && !db.IsNoRows(err) {
		return "", err
	}
	if round.CheckpointID != "" {
		return round.CheckpointID, nil
	}
	checkpointID, err := b.unrecordedCheckpoint(ctx, result, roots)
	if err != nil {
		return "", err
	}
	if _, err := b.store.queries.RecordWorkerRoundCheckpoint(ctx, db.RecordWorkerRoundCheckpointParams{CheckpointID: checkpointID, JobID: result.ID}); err != nil {
		return "", err
	}
	return checkpointID, nil
}

func (b *BranchService) unrecordedCheckpoint(ctx context.Context, result *api.WorkerTask, roots []projectroot.RootRef) (string, error) {
	if overlay := strings.TrimSpace(result.WorkspaceOverlayPath); overlay != "" {
		b.mu.Lock()
		publisher := b.workerWorkspace
		b.mu.Unlock()
		if publisher == nil {
			return "", fmt.Errorf("%w: job %s has no checkpoint store", ErrNotStored, result.ID)
		}
		// The overlay is a delta over the result's own base, so that link joins the chain.
		parent, err := b.stackedParentCheckpoint(ctx, result, roots)
		if err != nil {
			return "", err
		}
		return publisher.PublishSealedOverlayCheckpoint(ctx, workspace.SealedOverlay{
			JobID: result.ID, ProjectID: result.ProjectID, BaselinePath: result.WorkspaceBaselinePath, OverlayPath: overlay, Roots: roots,
			ParentCheckpointID: parent,
		})
	}
	// Rounds share a lane's branch, so its last checkpoint may be another round's.
	storeDir, checkpointID, published := workspace.BranchCheckpoint(result.WorkspaceRoot)
	if !published {
		return "", fmt.Errorf("%w: job %s", ErrNotStored, result.ID)
	}
	store, err := checkpoint.NewStore(storeDir)
	if err != nil {
		return "", err
	}
	manifest, err := store.LoadManifest(checkpointID)
	if err != nil {
		return "", fmt.Errorf("%w: job %s: %w", ErrNotStored, result.ID, err)
	}
	if manifest.WorkerID != result.ID {
		return "", fmt.Errorf("%w: job %s", ErrNotStored, result.ID)
	}
	return checkpointID, nil
}
