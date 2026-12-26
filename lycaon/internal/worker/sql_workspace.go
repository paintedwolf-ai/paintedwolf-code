package worker

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// SetChildSessionID records the child session for transcript drill-down.
func (s *SQLStore) SetChildSessionID(ctx context.Context, jobID, childSessionID string) error {
	jobID = strings.TrimSpace(jobID)
	childSessionID = strings.TrimSpace(childSessionID)
	if jobID == "" || childSessionID == "" {
		return fmt.Errorf("job_id and child_session_id required")
	}
	return s.mutateInTx(ctx, jobID, func(q *db.Queries) error {
		if err := q.SetWorkerJobChildSession(ctx, db.SetWorkerJobChildSessionParams{
			ChildSessionID: db.NullString(childSessionID),
			ID:             jobID,
		}); err != nil {
			return err
		}
		_, err := q.BindWorkerChildByJob(ctx, db.BindWorkerChildByJobParams{
			ChildSessionID: db.NullString(childSessionID), UpdatedAt: timelayout.Format(time.Now().UTC()), JobID: jobID,
		})
		return err
	})
}

// SetWorkerWorkspace binds one branch snapshot and its exact baseline.
func (s *SQLStore) SetWorkerWorkspace(ctx context.Context, jobID, root, baselinePath string) (bool, error) {
	jobID = strings.TrimSpace(jobID)
	root = strings.TrimSpace(root)
	baselinePath = strings.TrimSpace(baselinePath)
	if jobID == "" || root == "" {
		return false, nil
	}
	if baselinePath == "" {
		if uses, err := workspace.BranchUsesCheckpoints(root); err != nil || !uses {
			return false, err
		}
	}
	baselineID, relpath, err := s.workspaceIdentity(root, baselinePath)
	if err != nil {
		return false, err
	}
	return s.casInTx(ctx, jobID, func(q *db.Queries) (int64, error) {
		return q.SetWorkerJobWorkspace(ctx, db.SetWorkerJobWorkspaceParams{
			WorkspaceRelpath:    db.NullString(relpath),
			WorkspaceBaselineID: db.NullString(baselineID),
			ID:                  jobID,
		})
	})
}

// PendingOverlay is a completed job whose overlay awaits promotion.
type PendingOverlay struct {
	JobID string
	// ParentSessionID is the session that dispatched the job.
	ParentSessionID string
}

// ListPendingOverlays returns completed jobs whose overlays await promotion, oldest first.
func (s *SQLStore) ListPendingOverlays(ctx context.Context) ([]PendingOverlay, error) {
	rows, err := s.queries.ListPendingOverlayWorkerJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]PendingOverlay, 0, len(rows))
	for _, row := range rows {
		out = append(out, PendingOverlay{JobID: row.ID, ParentSessionID: strings.TrimSpace(row.ParentSessionID.String)})
	}
	return out, nil
}

// ClearWorkerWorkspace clears branch metadata after merge or abort.
func (s *SQLStore) ClearWorkerWorkspace(ctx context.Context, jobID string) error {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil
	}
	return s.mutateInTx(ctx, jobID, func(q *db.Queries) error {
		return q.ClearWorkerJobWorkspaceRoot(ctx, jobID)
	})
}

// lastRoundKeptInWorkspace names the last ended round whose changes only the workspace at root has,
// ordered by worker_rounds.ordinal (never by wall clock). A workspace without rounds has at most one
// kept job; more than one is an error.
func (s *SQLStore) lastRoundKeptInWorkspace(ctx context.Context, root string) (string, error) {
	_, relpath, err := s.workspaceIdentity(root, "")
	if err != nil {
		return "", err
	}
	rows, err := s.queries.ListWorkerJobsKeptInWorkspace(ctx, relpath)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	if rows[0].RoundOrdinal.Valid {
		return rows[0].ID, nil
	}
	if len(rows) > 1 {
		return "", fmt.Errorf("workspace %s has %d kept jobs without round ordinals", root, len(rows))
	}
	return rows[0].ID, nil
}

// settleKeptChanges records what became of changes that only a workspace had: a checkpoint keeps them
// pending under their result, and an empty one says that there are none.
func (s *SQLStore) settleKeptChanges(ctx context.Context, jobID, checkpointID string) (bool, error) {
	return s.casInTx(ctx, jobID, func(q *db.Queries) (int64, error) {
		n, err := q.SettleWorkerJobKeptInWorkspace(ctx, db.SettleWorkerJobKeptInWorkspaceParams{KeptCheckpoint: checkpointID, ID: jobID})
		if err != nil || n != 1 || checkpointID == "" {
			return n, err
		}
		if err := q.SetSettledWorkerRoundCheckpoint(ctx, db.SetSettledWorkerRoundCheckpointParams{CheckpointID: checkpointID, JobID: jobID}); err != nil {
			return 0, err
		}
		return n, releaseCarriedChanges(ctx, q, jobID, checkpointID)
	})
}

// releaseCarriedChanges ends the wait of earlier rounds whose changes the job's checkpoint now holds,
// because they were left in the same workspace.
func releaseCarriedChanges(ctx context.Context, q *db.Queries, jobID, checkpointID string) error {
	if checkpointID == "" {
		return nil
	}
	return q.ReleaseCarriedWorkerJobWorkspaces(ctx, jobID)
}

// workspaceIdentity maps a branch and its baseline to their stored addresses.
func (s *SQLStore) workspaceIdentity(root, baseline string) (string, string, error) {
	dataDir, err := s.jobs.DataDir()
	if err != nil {
		return "", "", err
	}
	// A branch captured by checkpoint records no baseline.
	id := ""
	if strings.TrimSpace(baseline) != "" {
		id, err = workspacebaseline.ID(baseline)
		if err != nil {
			return "", "", err
		}
		resolved, err := workspacebaseline.Path(dataDir, id)
		if err != nil {
			return "", "", err
		}
		if filepath.Clean(baseline) != resolved {
			return "", "", fmt.Errorf("worker baseline is outside the active installation")
		}
	}
	rel, ok, err := workerplacement.LogicalFromPhysical(dataDir, root)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", fmt.Errorf("worker branch is outside the active installation")
	}
	return id, rel, nil
}
