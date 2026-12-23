package workerrecords

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Lane is the workspace a worker currently holds.
type Lane struct {
	WorkerID   string
	Generation int64
	// Root is the branch the lane was prepared at.
	Root       string
	PreparedAt string
	// JobID is the first round to run in the lane, or the worker's latest
	// round while a refreshed lane waits for one.
	JobID string
	// LatestJobID is the worker's latest round.
	LatestJobID string
	// BaselineID and BaselineSHA256 name the snapshot the first round started
	// from, when the host stored one.
	BaselineID, BaselineSHA256 string
}

// ReadLanesTx reads the current lane of each worker the actor may see: a
// coordinator's workers, or the worker itself.
func ReadLanesTx(ctx context.Context, tx *sql.Tx, actorSessionID string, isWorker bool) ([]Lane, error) {
	if tx == nil {
		return nil, errors.New("workerrecords: read transaction required")
	}
	actorSessionID = strings.TrimSpace(actorSessionID)
	if actorSessionID == "" {
		return nil, nil
	}
	scope := "w.session_id"
	if isWorker {
		scope = "w.child_session_id"
	}
	rows, err := tx.QueryContext(ctx, `
		WITH lanes AS (
			SELECT w.id AS worker_id, p.binding_generation, p.preparation_ref, p.created_at,
			       (SELECT r.job_id FROM worker_rounds r WHERE r.worker_id = w.id ORDER BY r.ordinal DESC LIMIT 1) AS latest,
			       (SELECT r.job_id FROM worker_rounds r
			        WHERE r.worker_id = w.id AND (r.settled_at IS NULL OR r.settled_at >= p.created_at)
			        ORDER BY r.ordinal LIMIT 1) AS first
			FROM workers w JOIN worker_workspace_preparations p ON p.worker_id = w.id
			WHERE `+scope+` = ?
			  AND p.generation = (SELECT MAX(q.generation) FROM worker_workspace_preparations q WHERE q.worker_id = w.id)
		)
		SELECT l.worker_id, l.binding_generation, l.preparation_ref, l.created_at,
		       COALESCE(l.first, l.latest, ''), COALESCE(l.latest, ''), COALESCE(b.id, ''), COALESCE(b.manifest_sha256, '')
		FROM lanes l
		LEFT JOIN worker_jobs j ON j.id = l.first
		LEFT JOIN worker_baselines b ON b.id = j.workspace_baseline_id
		ORDER BY l.created_at, l.worker_id`, actorSessionID)
	if err != nil {
		return nil, fmt.Errorf("read worker lanes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Lane
	for rows.Next() {
		var l Lane
		if err := rows.Scan(&l.WorkerID, &l.Generation, &l.Root, &l.PreparedAt, &l.JobID, &l.LatestJobID, &l.BaselineID, &l.BaselineSHA256); err != nil {
			return nil, fmt.Errorf("scan worker lane: %w", err)
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// LineageResult is a result as workspace lineage names it.
type LineageResult struct {
	ResultID, JobID string
	CheckpointID    string
	OverlayID       string
	// LandedAt is when the project took the result's changes; empty until then.
	LandedAt string
}

// ReadLineageResultsTx reads the results of a coordinator's workers in the
// order they were recorded.
func ReadLineageResultsTx(ctx context.Context, tx *sql.Tx, coordinatorSessionID string) ([]LineageResult, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT res.id, j.id, r.checkpoint_id, COALESCE(j.workspace_overlay_id, ''),
		       COALESCE(CASE WHEN d.change_state = 'landed' THEN d.changed_at END, c.created_at, '')
		FROM workers w
		JOIN worker_rounds r ON r.worker_id = w.id
		JOIN worker_jobs j ON j.id = r.job_id
		JOIN worker_results res ON res.worker_job_id = j.id
		LEFT JOIN worker_result_dispositions d ON d.result_id = res.id
		LEFT JOIN landed_changes c ON c.worker_job_id = j.id
		WHERE w.session_id = ? AND r.settled_at IS NOT NULL
		ORDER BY res.created_at, res.id`, strings.TrimSpace(coordinatorSessionID))
	if err != nil {
		return nil, fmt.Errorf("read lineage results: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []LineageResult
	for rows.Next() {
		var r LineageResult
		if err := rows.Scan(&r.ResultID, &r.JobID, &r.CheckpointID, &r.OverlayID, &r.LandedAt); err != nil {
			return nil, fmt.Errorf("scan lineage result: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CoordinatorSessionTx is the session whose workers the actor's session belongs to.
func CoordinatorSessionTx(ctx context.Context, tx *sql.Tx, actorSessionID string, isWorker bool) (string, error) {
	if !isWorker {
		return strings.TrimSpace(actorSessionID), nil
	}
	var session string
	err := tx.QueryRowContext(ctx, `SELECT session_id FROM workers WHERE child_session_id = ?`, strings.TrimSpace(actorSessionID)).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return session, err
}
