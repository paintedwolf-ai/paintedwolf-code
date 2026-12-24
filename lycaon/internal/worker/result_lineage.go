package worker

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// Lineage reads the chat's write results from their rounds, and from their own
// branches where they run no round.
func (b *BranchService) Lineage(ctx context.Context, projectID, sessionID string) (*resultlineage.Lineage, error) {
	return b.lineage(ctx, b.store.queries, projectID, sessionID)
}

// LineageTx is Lineage as tx sees the records.
func (b *BranchService) LineageTx(ctx context.Context, tx *sql.Tx, projectID, sessionID string) (*resultlineage.Lineage, error) {
	return b.lineage(ctx, b.store.queries.WithTx(tx), projectID, sessionID)
}

func (b *BranchService) lineage(ctx context.Context, queries *db.Queries, projectID, sessionID string) (*resultlineage.Lineage, error) {
	rows, err := queries.ListSessionWriteResults(ctx, db.ListSessionWriteResultsParams{SessionID: sessionID, ProjectID: projectID})
	if err != nil {
		return nil, fmt.Errorf("read the chat's results: %w", err)
	}
	held := map[string]bool{}
	for _, row := range rows {
		held[row.CheckpointID] = row.CheckpointID != ""
	}
	results := make([]resultlineage.Result, 0, len(rows))
	for _, row := range rows {
		status := api.WorkerMergeStatus(row.MergeStatus)
		if status == "" && row.RoundSettled != 0 && row.CheckpointID == "" {
			// It ended without a result; its worker's next round takes the work on.
			continue
		}
		result := resultlineage.Result{JobID: row.ID, WorkerID: row.WorkerID, CheckpointID: row.CheckpointID, Status: status}
		open := status == "" || status.IsInFlight()
		if row.CheckpointID == "" && row.WorkspaceRelpath != "" && (open || row.WorkerID == "" && status != api.WorkerMergeStatusMerged) {
			b.readBranchResult(row, held, &result)
		}
		results = append(results, result)
	}
	return resultlineage.New(results, b.readCheckpoint), nil
}

// LandingUnsettled reports an unsettled landing that shares changes with a job's
// result. A result whose lineage cannot be read may share any that is under way.
func (b *BranchService) LandingUnsettled(ctx context.Context, jobID string) (bool, error) {
	applying, err := b.store.ListMergeApplying(ctx)
	if err != nil || len(applying) == 0 {
		return false, err
	}
	task, ok, err := b.store.readTask(ctx, jobID)
	if err != nil || !ok {
		return false, err
	}
	lineage, err := b.Lineage(ctx, task.ProjectID, task.ParentSessionID)
	if err != nil {
		return false, err
	}
	landings, err := lineage.Landings(jobID)
	if err != nil {
		slog.WarnContext(ctx, "read which landings share a result's changes", "job_id", jobID, "error", err)
		return true, nil
	}
	return len(landings) > 0, nil
}

// readBranchResult fills in what only a job's branch records.
func (b *BranchService) readBranchResult(row db.ListSessionWriteResultsRow, held map[string]bool, result *resultlineage.Result) {
	root, err := b.store.jobs.BranchRoot(row.WorkspaceRelpath)
	if err != nil {
		result.Unread = err
		return
	}
	if result.Status != "" && row.WorkerID == "" && row.WorkspaceOverlayID == "" {
		_, result.CheckpointID, _ = workspace.BranchCheckpoint(root)
	}
	if result.CheckpointID == "" {
		result.StartsFrom, result.Unread = workspace.RoundStart(root, func(checkpointID string) bool { return held[checkpointID] })
	}
}

func (b *BranchService) readCheckpoint(checkpointID string) (resultlineage.Checkpoint, error) {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if ws == nil {
		return resultlineage.Checkpoint{}, errors.New("no checkpoint store")
	}
	coordinator, err := ws.CheckpointCoordinator()
	if err != nil {
		return resultlineage.Checkpoint{}, err
	}
	manifest, err := coordinator.CheckpointStore().LoadManifest(checkpointID)
	if err != nil {
		return resultlineage.Checkpoint{}, err
	}
	return resultlineage.Checkpoint{Parents: manifest.ParentCheckpoints, Publisher: manifest.WorkerID}, nil
}

// sealedOverlayPublisher states a finished materialized parent's overlay as a checkpoint.
type sealedOverlayPublisher interface {
	PublishSealedOverlayCheckpoint(ctx context.Context, sealed workspace.SealedOverlay) (string, error)
}

// stackedParentCheckpoint names the immutable checkpoint a job outside any worker round starts from:
// its base's result, or what remains of it once changes it carries were rejected or landed. Empty
// means the live project. A base still producing its result has nothing immutable to stack on: its
// working tree is never a source.
func (b *BranchService) stackedParentCheckpoint(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, publisher sealedOverlayPublisher) (string, error) {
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
	if !base.EffectiveScope().IsWrite() {
		return "", fmt.Errorf("base overlay %q has no complete branch", baseID)
	}
	lineage, err := b.Lineage(ctx, task.ProjectID, task.ParentSessionID)
	if err != nil {
		return "", err
	}
	result, _ := lineage.Result(baseID)
	if !result.Status.IsInFlight() || result.CheckpointID != "" {
		return lineage.BuildOn(baseID)
	}
	overlay := strings.TrimSpace(base.WorkspaceOverlayPath)
	if overlay == "" {
		return "", fmt.Errorf("base overlay %q has no published result to stack on", baseID)
	}
	if publisher == nil {
		return "", fmt.Errorf("base overlay %q has no checkpoint store", baseID)
	}
	if result.Unread != nil {
		return "", fmt.Errorf("base overlay %q: %w", baseID, result.Unread)
	}
	sealed := workspace.SealedOverlay{
		JobID: base.ID, ProjectID: base.ProjectID, BaselinePath: base.WorkspaceBaselinePath, OverlayPath: overlay, Roots: roots,
	}
	if len(result.StartsFrom) > 0 {
		// The base's result is its delta over what it started from, so that link joins the chain.
		sealed.ParentCheckpointID = result.StartsFrom[0]
	}
	published, err := publisher.PublishSealedOverlayCheckpoint(ctx, sealed)
	if err != nil {
		return "", err
	}
	point, _, err := lineage.RestartPoint(published)
	return point, err
}
