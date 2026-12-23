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
	SummaryStatus   string
	ResultID        string
	HasChanges      bool   // the round left changes under its result, however the host stores them
	ResultRef       string // worker_results.id when HasChanges; empty otherwise
	Accounted       bool   // worker_result_dispositions.accounted_at IS NOT NULL
	MergeStatus     string
	OutputReady     bool // api.WorkerOutputReady of the job: what waits for it may start
	ChangeState     string
	ShelveReason    string
	Disposition     string
	Brief           string
	ExecutionTarget string
	StartedAt       string
	CompletedAt     string
}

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
	where := `j.parent_session_id = ?`
	if isWorker {
		where = `j.child_session_id = ?`
	}
	args := []any{actorSessionID}
	if id := strings.TrimSpace(jobID); id != "" {
		where += ` AND j.id = ?`
		args = append(args, id)
	}
	return queryWorkerResults(ctx, tx, where, args...)
}

func queryWorkerResults(ctx context.Context, tx *sql.Tx, where string, args ...any) ([]WorkerResultRow, error) {
	query := `
		SELECT
			j.id,
			COALESCE(w.id, ''),
			COALESCE(w.name, j.agent_type, ''),
			COALESCE(j.parent_session_id, ''),
			COALESCE(j.child_session_id, ''),
			COALESCE(rd.ordinal, 1),
			COALESCE(
				NULLIF(json_extract(CASE WHEN json_valid(r.result_json) THEN r.result_json ELSE '{}' END, '$.status'), ''),
				NULLIF(json_extract(CASE WHEN json_valid(j.result_json) THEN j.result_json ELSE '{}' END, '$.status'), ''),
				CASE j.status
					WHEN 'completed' THEN 'complete'
					ELSE j.status
				END
			) AS summary_status,
			COALESCE(r.id, ''),
			CASE WHEN COALESCE(j.workspace_overlay_id, '') != '' OR COALESCE(rd.checkpoint_id, '') != ''
				OR COALESCE(j.merge_status, '') NOT IN ('', 'aborted') THEN 1 ELSE 0 END AS has_changes,
			CASE WHEN disp.accounted_at IS NOT NULL AND disp.accounted_at != '' THEN 1 ELSE 0 END AS accounted,
			COALESCE(j.merge_status, ''),
			j.status,
			COALESCE(json_extract(CASE WHEN json_valid(j.result_json) THEN j.result_json ELSE '{}' END, '$.status'), ''),
			COALESCE(json_extract(CASE WHEN json_valid(j.scope_json) THEN j.scope_json ELSE '{}' END, '$.mode'), ''),
			COALESCE(disp.change_state, ''),
			COALESCE(disp.shelve_reason, ''),
			COALESCE(rd.checkpoint_id, ''),
			COALESCE(disp.accounted_at, ''),
			COALESCE(rd.brief, ''),
			COALESCE(rd.execution_target, 'local'),
			COALESCE(j.started_at, ''),
			COALESCE(j.completed_at, '')
		FROM worker_jobs j
		LEFT JOIN worker_rounds rd ON rd.job_id = j.id
		LEFT JOIN workers w ON w.id = rd.worker_id
		LEFT JOIN worker_results r ON r.worker_job_id = j.id
		LEFT JOIN worker_result_dispositions disp ON disp.result_id = r.id
		WHERE ` + where + `
		ORDER BY j.created_at ASC, j.id ASC`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read worker results: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []WorkerResultRow
	for rows.Next() {
		var row WorkerResultRow
		var hasChanges, accounted int
		var checkpointID, accountedAt, jobStatus, resultStatus, scopeMode string
		if err := rows.Scan(
			&row.JobID,
			&row.WorkerID,
			&row.WorkerName,
			&row.ParentSessionID,
			&row.ChildSessionID,
			&row.Round,
			&row.SummaryStatus,
			&row.ResultID,
			&hasChanges,
			&accounted,
			&row.MergeStatus,
			&jobStatus,
			&resultStatus,
			&scopeMode,
			&row.ChangeState,
			&row.ShelveReason,
			&checkpointID,
			&accountedAt,
			&row.Brief,
			&row.ExecutionTarget,
			&row.StartedAt,
			&row.CompletedAt,
		); err != nil {
			return nil, fmt.Errorf("scan worker result row: %w", err)
		}
		row.OutputReady = api.WorkerOutputReady(&api.WorkerTask{
			Status: api.WorkerStatus(jobStatus), Result: &api.WorkerResult{Status: resultStatus},
			Scope: &api.TaskScope{Mode: api.TaskScopeMode(scopeMode)}, MergeStatus: api.WorkerMergeStatus(row.MergeStatus),
		})
		row.HasChanges = hasChanges != 0
		if row.HasChanges && row.ResultID != "" {
			row.ResultRef = row.ResultID
		}
		row.Accounted = accounted != 0
		if row.ResultID != "" {
			row.Disposition = ResultDisposition(row.ChangeState, checkpointID, accountedAt)
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
