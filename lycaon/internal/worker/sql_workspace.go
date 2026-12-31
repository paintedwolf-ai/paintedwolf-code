package worker

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// SetChildSessionID records the child session for transcript drill-down and
// binds its task start watermark in the same committing transaction.
func (s *SQLStore) SetChildSessionID(ctx context.Context, jobID, childSessionID string) error {
	jobID = strings.TrimSpace(jobID)
	childSessionID = strings.TrimSpace(childSessionID)
	if jobID == "" || childSessionID == "" {
		return fmt.Errorf("job_id and child_session_id required")
	}
	return s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		if err := q.SetWorkerJobChildSession(ctx, db.SetWorkerJobChildSessionParams{
			ChildSessionID: db.NullString(childSessionID),
			ID:             jobID,
		}); err != nil {
			return err
		}
		if _, err := q.BindWorkerChildByJob(ctx, db.BindWorkerChildByJobParams{
			ChildSessionID: db.NullString(childSessionID), UpdatedAt: timelayout.Format(time.Now().UTC()), JobID: jobID,
		}); err != nil {
			return err
		}
		if err := questionledgers.RecordTaskStartedTx(ctx, tx, "worker", jobID); err != nil {
			return err
		}
		return s.emitJobTx(ctx, tx, jobID)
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
		checkpoints, err := workspace.BranchUsesCheckpoints(root)
		if err != nil || !checkpoints {
			return false, err
		}
	}
	baselineID, relpath, err := s.workspaceIdentity(root, baselinePath)
	if err != nil {
		return false, err
	}
	var start sql.NullString
	if baselinePath == "" {
		if _, err := s.queries.GetWorkerRoundByJob(ctx, jobID); err == nil {
			stateRoot, err := s.jobs.DataDir()
			if err != nil {
				return false, err
			}
			if id, err := workspace.RoundStart(ctx, stateRoot, root); err == nil {
				start = sql.NullString{String: id, Valid: true}
			}
		} else if !db.IsNoRows(err) {
			return false, err
		}
	} else {
		// A captured baseline already names the exact bytes at binding.
		start.Valid = true
	}
	var won bool
	err = s.inTx(ctx, func(q *db.Queries, tx *sql.Tx) error {
		if err := q.BindWorkerRoundStart(ctx, db.BindWorkerRoundStartParams{JobID: jobID, StartCheckpointID: start}); err != nil {
			return err
		}
		rows, err := q.SetWorkerJobWorkspace(ctx, db.SetWorkerJobWorkspaceParams{
			WorkspaceRelpath:    db.NullString(relpath),
			WorkspaceBaselineID: db.NullString(baselineID),
			ID:                  jobID,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return nil
		}
		won = true
		if start.Valid && start.String != "" {
			if err := s.saveWorkspaceChangesTx(ctx, tx, root); err != nil {
				return err
			}
		}
		return s.jobs.EnqueueJobEventTx(ctx, tx, s.outbox, jobID)
	})
	if err == nil && won {
		s.notify()
	}
	return won, err
}

// PendingOverlay is a completed job whose overlay awaits promotion.
type LandableOverlay struct {
	JobID string
	// ParentSessionID is the session that dispatched the job.
	ParentSessionID string
}

// ListLandableOverlays returns finished write jobs whose overlays can still be
// landed (including shelved results), oldest first.
func (s *SQLStore) ListLandableOverlays(ctx context.Context) ([]LandableOverlay, error) {
	rows, err := s.queries.ListLandableOverlayWorkerJobs(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]LandableOverlay, 0, len(rows))
	for _, row := range rows {
		out = append(out, LandableOverlay{JobID: row.ID, ParentSessionID: strings.TrimSpace(row.ParentSessionID.String)})
	}
	return out, nil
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

// TaskRootRefs returns a worker's captured or attached roots.
func TaskRootRefs(ctx context.Context, task *api.WorkerTask, projects ProjectStore) []projectroot.RootRef {
	if task == nil {
		return nil
	}
	if branchRoot := strings.TrimSpace(task.WorkspaceRoot); branchRoot != "" {
		// The recorded topology outlives the tree, which retention may reclaim.
		roots, err := workspace.LoadBranchRoots(branchRoot)
		if err != nil {
			return nil
		}
		return roots
	}
	if projects != nil && strings.TrimSpace(task.ProjectID) != "" {
		p, err := projects.Get(ctx, task.ProjectID)
		if err != nil || p == nil {
			return nil
		}
		return project.RootRefsFrom(p)
	}
	path := strings.TrimSpace(task.WorkspacePath)
	rootID := strings.TrimSpace(task.WorkspaceRootID)
	if path == "" || rootID == "" {
		return nil
	}
	return []projectroot.RootRef{{
		ID:        rootID,
		Label:     filepath.Base(filepath.Clean(path)),
		Path:      path,
		IsPrimary: true,
	}}
}
