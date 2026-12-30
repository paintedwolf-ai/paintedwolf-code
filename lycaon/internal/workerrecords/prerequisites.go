package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// maxPrerequisiteWalk bounds the workers a cycle check visits.
const maxPrerequisiteWalk = 256

// normalizeWorkerNames trims, deduplicates and sorts producer worker names.
func normalizeWorkerNames(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// checkNoCycle refuses producer when it already waits, directly or through
// other workers, on consumer. The walk is bounded.
func checkNoCycle(ctx context.Context, q *db.Queries, consumer, producer string) error {
	seen := map[string]bool{producer: true}
	queue := []string{producer}
	for len(queue) > 0 {
		if len(seen) > maxPrerequisiteWalk {
			return ErrPrerequisiteDepth
		}
		next := queue[0]
		queue = queue[1:]
		upstream, err := q.ListWorkerProducerIDs(ctx, next)
		if err != nil {
			return err
		}
		for _, id := range upstream {
			if !id.Valid {
				continue
			}
			if id.String == consumer {
				return ErrPrerequisiteCycle
			}
			if !seen[id.String] {
				seen[id.String] = true
				queue = append(queue, id.String)
			}
		}
	}
	return nil
}

// Dependency is one recorded prerequisite.
type Dependency struct {
	ProducerWorkerID string `json:"producer_worker_id,omitempty"`
	BaseResultID     string `json:"base_result_id,omitempty"`
}

// Dependencies lists a worker's prerequisites.
func (s *Store) Dependencies(ctx context.Context, actor Actor, workerID string) ([]Dependency, error) {
	if err := actor.check(); err != nil {
		return nil, err
	}
	w, _, err := loadWorker(ctx, s.q, actor, workerID)
	if err != nil {
		return nil, err
	}
	rows, err := s.q.ListWorkerDependencies(ctx, w.ID)
	if err != nil {
		return nil, err
	}
	out := make([]Dependency, 0, len(rows))
	for _, d := range rows {
		out = append(out, Dependency{ProducerWorkerID: d.ProducerWorkerID.String, BaseResultID: d.BaseResultID.String})
	}
	return out, nil
}

// BaseResultByJob returns the base result handle recorded in worker_dependencies
// for the worker owning jobID, or "" when the job has no worker or no base dependency.
func (s *Store) BaseResultByJob(ctx context.Context, jobID string) (string, error) {
	round, ok, err := s.RoundByJob(ctx, jobID)
	if err != nil || !ok {
		return "", err
	}
	rows, err := s.q.ListWorkerDependencies(ctx, round.WorkerID)
	if err != nil {
		return "", err
	}
	for _, d := range rows {
		if d.BaseResultID.Valid && strings.TrimSpace(d.BaseResultID.String) != "" {
			return strings.TrimSpace(d.BaseResultID.String), nil
		}
	}
	return "", nil
}

// ResultUnchanged reports whether jobID's stored job row proves the worker
// completed with zero file changes (status = 'complete', merge_status = 'aborted',
// and a present report). Failed or canceled jobs never count as unchanged. If an
// aborted complete row contradicts itself by carrying a sealed overlay or
// recorded changed paths, ResultUnchanged returns an error rather than true.
func (s *Store) ResultUnchanged(ctx context.Context, jobID string) (bool, error) {
	var status, mergeStatus, overlayID, resultJSON string
	err := s.handle.QueryRowContext(ctx,
		`SELECT COALESCE(status, ''), COALESCE(merge_status, ''), COALESCE(workspace_overlay_id, ''), COALESCE(result_json, '') FROM worker_jobs WHERE id = ?`,
		strings.TrimSpace(jobID),
	).Scan(&status, &mergeStatus, &overlayID, &resultJSON)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(status) != "complete" || strings.TrimSpace(mergeStatus) != "aborted" {
		return false, nil
	}
	raw := strings.TrimSpace(resultJSON)
	if raw == "" {
		return false, nil
	}
	if strings.TrimSpace(overlayID) != "" {
		return false, fmt.Errorf("worker %s has aborted complete status with sealed overlay %q", jobID, overlayID)
	}
	var parsed struct {
		ChangeReport *struct {
			ChangedPaths []string `json:"changed_paths"`
		} `json:"change_report"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return false, err
	}
	if parsed.ChangeReport != nil && len(parsed.ChangeReport.ChangedPaths) > 0 {
		return false, fmt.Errorf("worker %s has aborted complete status with %d changed paths in report", jobID, len(parsed.ChangeReport.ChangedPaths))
	}
	return true, nil
}

// FolderSource describes where a recorded job's workspace folders can be read:
// its recorded workspace_roots_json (for jobs created with folder recording),
// plus its branch folder path on disk for older jobs without a recorded list.
type FolderSource struct {
	JobID          string
	ResultID       string
	RootsJSON      string
	WorkspaceRel   string
	DataDir        string
	PreparationRef string
}

// CheckpointFolderSource returns the folder source of the job that produced
// checkpointID, or ok=false when no round recorded that checkpoint.
func (s *Store) CheckpointFolderSource(ctx context.Context, checkpointID string) (FolderSource, bool, error) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		return FolderSource{}, false, nil
	}
	var src FolderSource
	err := s.handle.QueryRowContext(ctx, `
		SELECT r.job_id,
		       COALESCE(res.id, ''),
		       COALESCE(j.workspace_roots_json, ''),
		       COALESCE(j.workspace_relpath, ''),
		       COALESCE((
		           SELECT p.preparation_ref
		           FROM worker_workspace_preparations p
		           WHERE p.worker_id = r.worker_id
		           ORDER BY p.binding_generation DESC
		           LIMIT 1
		       ), '')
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
	src.DataDir = db.DataDir(s.handle)
	return src, true, nil
}

// JobFolderSource returns the folder source of jobID, or ok=false when no
// worker_jobs row exists for that job.
func (s *Store) JobFolderSource(ctx context.Context, jobID string) (FolderSource, bool, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return FolderSource{}, false, nil
	}
	var src FolderSource
	err := s.handle.QueryRowContext(ctx, `
		SELECT j.id,
		       COALESCE(res.id, ''),
		       COALESCE(j.workspace_roots_json, ''),
		       COALESCE(j.workspace_relpath, ''),
		       COALESCE((
		           SELECT p.preparation_ref
		           FROM worker_workspace_preparations p
		           WHERE p.worker_id = r.worker_id
		           ORDER BY p.binding_generation DESC
		           LIMIT 1
		       ), '')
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
	src.DataDir = db.DataDir(s.handle)
	return src, true, nil
}
