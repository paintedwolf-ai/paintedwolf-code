package scan

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// WorkerSource identifies a private snapshot independently of the
// lifetime of its branch directory. The job names the worker's round.
type WorkerSource struct {
	WorkerID        string `json:"worker_id"`
	JobID           string `json:"job_id"`
	ParentSessionID string `json:"parent_session_id"`
	ProjectID       string `json:"project_id"`
	RootID          string `json:"root_id"`
	Incarnation     string `json:"incarnation"`
	ProjectRoot     string `json:"project_root"`
}

// PolicyRoot identifies the project folder whose scanner selection applies.
func PolicyRoot(canonicalPath string, worker *WorkerSource) string {
	if worker != nil {
		return worker.ProjectRoot
	}
	return canonicalPath
}

// WorkerSource returns the private worker ownership recorded for scanID, or nil
// for project scans.
func (s *ReadStore) WorkerSource(ctx context.Context, scanID string) (*WorkerSource, error) {
	if s == nil || s.tx == nil || s.tx.queries == nil {
		return nil, nil
	}
	return workerSourceTx(ctx, s.tx.queries, scanID)
}

// WorkerSource returns the private worker ownership recorded for scanID, or nil
// for project scans.
func (s *FullPassStore) WorkerSource(ctx context.Context, scanID string) (*WorkerSource, error) {
	if s == nil {
		return nil, nil
	}
	return s.reads.WorkerSource(ctx, scanID)
}

func workerSourceTx(ctx context.Context, q *db.Queries, scanID string) (*WorkerSource, error) {
	scanID = strings.TrimSpace(scanID)
	if q == nil || scanID == "" {
		return nil, nil
	}
	facts, err := q.GetScanRunFacts(ctx, scanID)
	if err != nil {
		if db.IsNoRows(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("scan %s authority facts: %w", scanID, err)
	}
	return parseWorkerSourceJSON(scanID, facts.WorkerSourceJson)
}

func parseWorkerSourceJSON(scanID, raw string) (*WorkerSource, error) {
	if raw == "" {
		return nil, nil
	}
	var source WorkerSource
	if err := json.Unmarshal([]byte(raw), &source); err != nil {
		return nil, fmt.Errorf("worker scan %s: %w", scanID, err)
	}
	return &source, nil
}
