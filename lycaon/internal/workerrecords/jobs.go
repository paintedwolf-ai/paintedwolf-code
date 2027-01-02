package workerrecords

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// Jobs reads what the jobs behind worker rounds recorded about their folders
// and results. It checks no actor and changes nothing.
type Jobs struct {
	handle db.Handle
	q      *db.Queries
}

// JobsOf reads the jobs of the rounds in s.
func JobsOf(s *Store) Jobs { return Jobs{handle: s.handle, q: s.q} }

// ResultUnchanged checks a migrated result without a recorded checkpoint.
// A completed job must have a completed report and no evidence of edits.
func (j Jobs) ResultUnchanged(ctx context.Context, jobID string) (bool, error) {
	job, err := j.q.GetWorkerJob(ctx, jobID)
	if err != nil {
		return false, err
	}
	if job.Status != string(api.WorkerStatusComplete) || job.MergeStatus.String != string(api.WorkerMergeStatusAborted) {
		return false, nil
	}
	var result *api.WorkerResult
	if err := db.UnmarshalJSON(job.ResultJson, &result); err != nil {
		return false, err
	}
	if result == nil || result.Status != string(api.WorkerSummaryStatusComplete) {
		return false, nil
	}
	if job.WorkspaceOverlayID.String != "" {
		return false, fmt.Errorf("worker %s has aborted complete status with sealed overlay %q", jobID, job.WorkspaceOverlayID.String)
	}
	if report := result.ChangeReport; report != nil {
		if len(report.ChangedPaths) > 0 || report.Changed != nil && !report.Changed.Empty() ||
			report.WorkspaceDirty || report.ChangesInRecoveryFolder || report.ChangesInWorkspace != "" || len(report.DiffStat) > 0 {
			return false, fmt.Errorf("worker %s has aborted complete status but reports changes", jobID)
		}
	}
	return true, nil
}

// FolderSource describes where a recorded job's workspace folders can be read:
// its recorded workspace_roots_json (for jobs created with folder recording),
// plus the branch folder of its round on disk for older jobs without a recorded list.
type FolderSource struct {
	JobID          string
	ResultID       string
	RootsJSON      string
	WorkspaceRel   string
	DataDir        string
	PreparationRef string
}

// roundPreparationRef selects the workspace that round r ran in: the last one
// prepared before it settled. It is empty once that folder is released.
const roundPreparationRef = `COALESCE((
		           SELECT p.preparation_ref
		           FROM worker_workspace_preparations p
		           WHERE p.worker_id = r.worker_id AND p.created_at <= COALESCE(r.settled_at, p.created_at)
		           ORDER BY p.generation DESC
		           LIMIT 1
		       ), '')`

// CheckpointFolderSource returns the folder source of the job that produced
// checkpointID, or ok=false when no round recorded that checkpoint.
func (j Jobs) CheckpointFolderSource(ctx context.Context, checkpointID string) (FolderSource, bool, error) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		return FolderSource{}, false, nil
	}
	var src FolderSource
	err := j.handle.QueryRowContext(ctx, `
		SELECT r.job_id,
		       COALESCE(res.id, ''),
		       COALESCE(j.workspace_roots_json, ''),
		       COALESCE(j.workspace_relpath, ''),
		       `+roundPreparationRef+`
		FROM worker_rounds r
		LEFT JOIN worker_jobs j ON j.id = r.job_id
		LEFT JOIN worker_results res ON res.worker_job_id = r.job_id
		WHERE r.checkpoint_id = ?
		ORDER BY r.ordinal DESC
		LIMIT 1`, checkpointID,
	).Scan(&src.JobID, &src.ResultID, &src.RootsJSON, &src.WorkspaceRel, &src.PreparationRef)
	if errors.Is(err, sql.ErrNoRows) {
		return FolderSource{}, false, nil
	}
	if err != nil {
		return FolderSource{}, false, err
	}
	src.DataDir = db.DataDir(j.handle)
	return src, true, nil
}

// JobFolderSource returns the folder source of jobID, or ok=false when no
// worker_jobs row exists for that job.
func (j Jobs) JobFolderSource(ctx context.Context, jobID string) (FolderSource, bool, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return FolderSource{}, false, nil
	}
	var src FolderSource
	err := j.handle.QueryRowContext(ctx, `
		SELECT j.id,
		       COALESCE(res.id, ''),
		       COALESCE(j.workspace_roots_json, ''),
		       COALESCE(j.workspace_relpath, ''),
		       `+roundPreparationRef+`
		FROM worker_jobs j
		LEFT JOIN worker_rounds r ON r.job_id = j.id
		LEFT JOIN worker_results res ON res.worker_job_id = j.id
		WHERE j.id = ?
		LIMIT 1`, jobID,
	).Scan(&src.JobID, &src.ResultID, &src.RootsJSON, &src.WorkspaceRel, &src.PreparationRef)
	if errors.Is(err, sql.ErrNoRows) {
		return FolderSource{}, false, nil
	}
	if err != nil {
		return FolderSource{}, false, err
	}
	src.DataDir = db.DataDir(j.handle)
	return src, true, nil
}
