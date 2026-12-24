package workerrecords

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerResultRow is the internal host-shaped projection of a worker job's
// execution, result handle, accounting disposition, and promotion state.
// This reader is internal: it is absent from .tables and feeds the computed
// tasks (worker kind), worker_details, and requirements (promotion kind)
// relations inside the statement's read transaction.
type WorkerResultRow struct {
	JobID           string
	WorkerID        string
	WorkerName      string
	ParentSessionID string
	ChildSessionID  string
	Round           int64
	JobStatus       api.WorkerStatus
	ResultStatus    string // the status the result declares; empty without one
	ResultID        string
	HasOverlay      bool
	ResultRef       string // worker_results.id when workspace_overlay_id is non-NULL; empty otherwise
	KeptChanges     bool   // the result left changes to promote: an overlay, or a stopped round's checkpoint
	Accounted       bool   // worker_result_dispositions.accounted_at IS NOT NULL
	MergeStatus     string
	ChangeState     string
	ShelveReason    string
	Disposition     string
	Brief           string
	ExecutionTarget string
	StartedAt       string
	CompletedAt     string
	ReviewOf        string // the result this round reviews
	RootID          string
	WorkflowRunID   string
	WorkflowPhase   string
	WorkflowWorkID  string
	SpawnReason     string
	Turns           *int64 // nil until the round reports progress
	ToolCalls       *int64
}

const workerResultSelect = `
	SELECT
		j.id,
		COALESCE(w.id, ''),
		COALESCE(w.name, j.agent_type, ''),
		COALESCE(j.parent_session_id, ''),
		COALESCE(j.child_session_id, ''),
		COALESCE(rd.ordinal, 1),
		j.status,
		COALESCE(
			NULLIF(json_extract(CASE WHEN json_valid(r.result_json) THEN r.result_json ELSE '{}' END, '$.status'), ''),
			NULLIF(json_extract(CASE WHEN json_valid(j.result_json) THEN j.result_json ELSE '{}' END, '$.status'), ''),
			''
		) AS result_status,
		COALESCE(r.id, ''),
		CASE WHEN j.workspace_overlay_id IS NOT NULL AND j.workspace_overlay_id != '' THEN 1 ELSE 0 END AS has_overlay,
		CASE WHEN disp.accounted_at IS NOT NULL AND disp.accounted_at != '' THEN 1 ELSE 0 END AS accounted,
		COALESCE(j.merge_status, ''),
		COALESCE(disp.change_state, ''),
		COALESCE(disp.shelve_reason, ''),
		COALESCE(rd.checkpoint_id, ''),
		COALESCE(disp.accounted_at, ''),
		COALESCE(rd.brief, ''),
		COALESCE(rd.execution_target, 'local'),
		COALESCE(j.started_at, ''),
		COALESCE(j.completed_at, ''),
		COALESCE(json_extract(NULLIF(rd.review_subject_json, ''), '$.result_id'), ''),
		COALESCE(j.workspace_root_id, ''),
		COALESCE(j.workflow_run_id, ''),
		j.workflow_phase,
		j.workflow_work_id,
		COALESCE(j.spawn_reason, ''),
		j.tool_loops_used,
		j.tool_calls_used
	FROM worker_jobs j
	LEFT JOIN worker_rounds rd ON rd.job_id = j.id
	LEFT JOIN workers w ON w.id = rd.worker_id
	LEFT JOIN worker_results r ON r.worker_job_id = j.id
	LEFT JOIN worker_result_dispositions disp ON disp.result_id = r.id`

// ReadWorkerResultsTx reads worker jobs, rounds, results, and dispositions
// inside tx so computed relations and revision checks observe one snapshot.
// When isWorker is true, only rows belonging to actorSessionID as child session
// are returned; otherwise rows belonging to actorSessionID as parent session
// are returned. Optional jobID narrows the query to a single job.
func ReadWorkerResultsTx(ctx context.Context, tx *sql.Tx, actorSessionID string, isWorker bool, jobID string) ([]WorkerResultRow, error) {
	if tx == nil {
		return nil, errors.New("workerrecords: read transaction required")
	}
	actorSessionID = strings.TrimSpace(actorSessionID)
	if actorSessionID == "" {
		return nil, nil
	}
	query := workerResultSelect + ` WHERE j.parent_session_id = ?`
	if isWorker {
		query = workerResultSelect + ` WHERE j.child_session_id = ?`
	}
	args := []any{actorSessionID}
	if id := strings.TrimSpace(jobID); id != "" {
		query += ` AND j.id = ?`
		args = append(args, id)
	}
	query += ` ORDER BY j.created_at ASC, j.id ASC`

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read worker results: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []WorkerResultRow
	for rows.Next() {
		var row WorkerResultRow
		var hasOverlay, accounted int
		var checkpointID, accountedAt string
		if err := rows.Scan(
			&row.JobID,
			&row.WorkerID,
			&row.WorkerName,
			&row.ParentSessionID,
			&row.ChildSessionID,
			&row.Round,
			&row.JobStatus,
			&row.ResultStatus,
			&row.ResultID,
			&hasOverlay,
			&accounted,
			&row.MergeStatus,
			&row.ChangeState,
			&row.ShelveReason,
			&checkpointID,
			&accountedAt,
			&row.Brief,
			&row.ExecutionTarget,
			&row.StartedAt,
			&row.CompletedAt,
			&row.ReviewOf,
			&row.RootID,
			&row.WorkflowRunID,
			&row.WorkflowPhase,
			&row.WorkflowWorkID,
			&row.SpawnReason,
			&row.Turns,
			&row.ToolCalls,
		); err != nil {
			return nil, fmt.Errorf("scan worker result row: %w", err)
		}
		row.HasOverlay = hasOverlay != 0
		if row.HasOverlay && row.ResultID != "" {
			row.ResultRef = row.ResultID
		}
		row.KeptChanges = row.ResultID != "" && (row.HasOverlay || checkpointID != "")
		row.Accounted = accounted != 0
		if row.ResultID != "" {
			row.Disposition = ResultDisposition(row.ChangeState, checkpointID, accountedAt)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
