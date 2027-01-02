package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChatResults is the write results of one chat, read at one moment.
type ChatResults struct {
	SessionID string
	*resultlineage.Lineage
}

func (c ChatResults) landed(jobIDs ...string) ChatResults {
	c.Lineage = c.Landed(jobIDs...)
	return c
}

func (b *BranchService) settledCheckpoints(ctx context.Context, projectID, sessionID string) (workspace.SettledCheckpoint, error) {
	rows, err := b.store.queries.ListSessionWriteResults(ctx, db.ListSessionWriteResultsParams{SessionID: sessionID, ProjectID: projectID})
	if err != nil {
		return nil, err
	}
	held := make(map[string]bool, len(rows))
	for _, row := range rows {
		if row.CheckpointID != "" {
			held[row.CheckpointID] = true
		}
	}
	return func(checkpointID string) bool { return held[checkpointID] }, nil
}

// Lineage reads the chat's write results from their rounds, and from their own
// branches where they run no round.
func (b *BranchService) Lineage(ctx context.Context, projectID, sessionID string) (*resultlineage.Lineage, error) {
	rows, err := b.store.queries.ListSessionWriteResults(ctx, db.ListSessionWriteResultsParams{SessionID: sessionID, ProjectID: projectID})
	if err != nil {
		return nil, fmt.Errorf("read the chat's results: %w", err)
	}
	held := map[string]bool{}
	for _, row := range rows {
		held[row.CheckpointID] = row.CheckpointID != ""
	}
	storeDirs := map[string]string{}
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
			if dir := b.readBranchResult(row, held, &result); dir != "" && result.CheckpointID != "" {
				storeDirs[result.CheckpointID] = dir
			}
		} else if row.CheckpointID != "" && row.WorkspaceRelpath != "" {
			if root, err := b.store.jobs.BranchRoot(row.WorkspaceRelpath); err == nil {
				if dir, _, err := workspace.ReadBranchCheckpoint(root); err == nil && dir != "" {
					storeDirs[row.CheckpointID] = dir
				}
			}
		}
		results = append(results, result)
	}
	return resultlineage.New(results, func(checkpointID string) (resultlineage.Checkpoint, error) {
		return b.readCheckpoint(checkpointID, storeDirs[checkpointID])
	}), nil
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
func (b *BranchService) readBranchResult(row db.ListSessionWriteResultsRow, held map[string]bool, result *resultlineage.Result) string {
	root, err := b.store.jobs.BranchRoot(row.WorkspaceRelpath)
	if err != nil {
		result.Unread = err
		return ""
	}
	var storeDir string
	if result.Status != "" && row.WorkerID == "" && row.WorkspaceOverlayID == "" {
		if dir, id, err := workspace.ReadBranchCheckpoint(root); err == nil {
			storeDir, result.CheckpointID = dir, id
		} else {
			result.Unread = err
			return ""
		}
	}
	if result.CheckpointID == "" {
		result.StartsFrom, result.Unread = workspace.BranchStartsFrom(root, func(checkpointID string) bool { return held[checkpointID] })
	}
	return storeDir
}

func (b *BranchService) readCheckpoint(checkpointID, storeDir string) (resultlineage.Checkpoint, error) {
	b.mu.Lock()
	ws := b.workerWorkspace
	b.mu.Unlock()
	if ws != nil {
		coordinator, err := ws.CheckpointCoordinator()
		if err == nil {
			manifest, err := coordinator.CheckpointStore().LoadManifest(checkpointID)
			if err == nil {
				return resultlineage.Checkpoint{Parents: manifest.ParentCheckpoints, Publisher: manifest.WorkerID}, nil
			}
			if storeDir == "" || (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, checkpoint.ErrCheckpointNotFound)) {
				return resultlineage.Checkpoint{}, err
			}
		} else if storeDir == "" {
			return resultlineage.Checkpoint{}, err
		}
	}
	if storeDir == "" {
		return resultlineage.Checkpoint{}, errors.New("no checkpoint store")
	}
	if _, err := os.Stat(storeDir); err != nil {
		return resultlineage.Checkpoint{}, err
	}
	store, err := checkpoint.NewStore(storeDir)
	if err != nil {
		return resultlineage.Checkpoint{}, err
	}
	manifest, err := store.LoadManifest(checkpointID)
	if err != nil {
		return resultlineage.Checkpoint{}, err
	}
	return resultlineage.Checkpoint{Parents: manifest.ParentCheckpoints, Publisher: manifest.WorkerID}, nil
}

func (s *MergeService) readResults(ctx context.Context, task *api.WorkerTask) (ChatResults, error) {
	if s.Branches == nil {
		return ChatResults{}, errors.New("merge service has no worker branches")
	}
	lineage, err := s.Branches.Lineage(ctx, task.ProjectID, task.ParentSessionID)
	return ChatResults{SessionID: task.ParentSessionID, Lineage: lineage}, err
}

// settledResults reads the chat's results once no landing that shares changes
// with task is unfinished. The caller holds the promote lock, under which a
// landing found applying was interrupted.
func (s *MergeService) settledResults(ctx context.Context, task *api.WorkerTask) (ChatResults, error) {
	chat, err := s.readResults(ctx, task)
	if err != nil {
		return ChatResults{}, err
	}
	landings, err := chat.Landings(task.ID)
	if err != nil {
		return ChatResults{}, s.rejectLineageUnreadable(ctx, task, err)
	}
	for _, jobID := range landings {
		other, ok := s.Queue.Get(jobID)
		if !ok || other == nil {
			return ChatResults{}, fmt.Errorf("job %s of an unfinished landing is gone", jobID)
		}
		reclaimed, err := s.reclaimOrphanedApply(ctx, other, jobID)
		if err != nil {
			return ChatResults{}, err
		}
		if !reclaimed {
			return ChatResults{}, s.rejectForObstacle(ctx, task.ID, &resultlineage.Obstacle{Block: resultlineage.BlockLanding, JobID: jobID})
		}
	}
	if len(landings) == 0 {
		return chat, nil
	}
	return s.readResults(ctx, task)
}

// landableResults is settledResults for a result that is to land with what it
// carries. It refuses one that cannot.
func (s *MergeService) landableResults(ctx context.Context, task *api.WorkerTask) (ChatResults, error) {
	chat, err := s.settledResults(ctx, task)
	if err != nil {
		return ChatResults{}, err
	}
	line, err := chat.Of(task.ID)
	if err != nil {
		return ChatResults{}, s.rejectLineageUnreadable(ctx, task, err)
	}
	if line.Obstacle != nil {
		return ChatResults{}, s.rejectForObstacle(ctx, task.ID, line.Obstacle)
	}
	return chat, nil
}

func (s *MergeService) rejectLineageUnreadable(ctx context.Context, task *api.WorkerTask, cause error) error {
	_ = session.ObserveResult(task, cause)
	overlayID := task.ID
	if handles := overlayHandles(ctx, s.Names, []string{task.ID}); len(handles) > 0 {
		overlayID = handles[0]
	}
	data := map[string]any{
		"overlay_id": overlayID,
		"job_id":     task.ID,
		"cause":      cause.Error(),
	}
	if task.WorkspaceRoot != "" {
		if info, statErr := os.Stat(task.WorkspaceRoot); statErr == nil && info.IsDir() {
			data["path"] = task.WorkspaceRoot
		}
	}
	return s.reject(ctx, policycode.OverlayResultUnreadable, data)
}

// rejectForObstacle names both results by handle, the form other calls accept.
func (s *MergeService) rejectForObstacle(ctx context.Context, jobID string, obstacle *resultlineage.Obstacle) error {
	data := map[string]any{"job_id": jobID}
	if obstacle.JobID != "" {
		if base := overlayHandles(ctx, s.Names, []string{obstacle.JobID}); len(base) > 0 {
			data["base_overlay_id"] = base[0]
		}
	}
	switch obstacle.Block {
	case resultlineage.BlockRefused:
		return s.reject(ctx, policycode.OverlayPromoteParentRejected, data)
	case resultlineage.BlockLanding:
		return s.reject(ctx, policycode.OverlayPromoteParentLanding, data)
	case resultlineage.BlockUnknown:
		return s.reject(ctx, policycode.OverlayPromoteParentUnrecorded, data)
	default:
		return fmt.Errorf("unknown landing obstacle %q", obstacle.Block)
	}
}
