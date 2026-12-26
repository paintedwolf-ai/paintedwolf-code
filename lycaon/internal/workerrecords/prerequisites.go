package workerrecords

import (
	"context"
	"encoding/json"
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
