package workerrecords

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ChangedResult is a job's result that holds changes, landed or not.
type ChangedResult struct {
	ResultID, JobID, WorkerID string
	// CheckpointID is the checkpoint its round settled on, or empty.
	CheckpointID string
}

// ReadChangedResultsTx reads the results with changes the actor may see: those
// of a coordinator's workers, or a worker's own.
func ReadChangedResultsTx(ctx context.Context, tx *sql.Tx, actorSessionID string, isWorker bool) ([]ChangedResult, error) {
	if tx == nil {
		return nil, errors.New("workerrecords: read transaction required")
	}
	actorSessionID = strings.TrimSpace(actorSessionID)
	if actorSessionID == "" {
		return nil, nil
	}
	scope := "j.parent_session_id"
	if isWorker {
		scope = "j.child_session_id"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT res.id, j.id, COALESCE(r.worker_id, ''),
		       COALESCE(CASE WHEN r.settled_at IS NOT NULL THEN r.checkpoint_id END, '')
		FROM worker_jobs j
		JOIN worker_results res ON res.worker_job_id = j.id
		LEFT JOIN worker_rounds r ON r.job_id = j.id
		WHERE `+scope+` = ?
		  AND (COALESCE(j.workspace_overlay_id, '') != '' OR COALESCE(r.checkpoint_id, '') != ''
		    OR COALESCE(NULLIF(j.merge_status, ''), ?) != ?)
		ORDER BY j.created_at, j.id`, actorSessionID, api.WorkerMergeStatusAborted, api.WorkerMergeStatusAborted)
	if err != nil {
		return nil, fmt.Errorf("read results with changes: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ChangedResult
	for rows.Next() {
		var r ChangedResult
		if err := rows.Scan(&r.ResultID, &r.JobID, &r.WorkerID, &r.CheckpointID); err != nil {
			return nil, fmt.Errorf("scan a result with changes: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
