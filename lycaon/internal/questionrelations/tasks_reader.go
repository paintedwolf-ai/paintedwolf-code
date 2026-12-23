package questionrelations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReadTasks computes tasks rows inside rc.Tx with kind and id pushdown.
// Watermarks (started_seq, settled_seq) come from durable task_event_watermarks
// captured at actual start and settlement in the active epoch and reader's
// permission scope, so pruning never alters bounds and withheld grants never
// leak watermarks.
func ReadTasks(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.TasksRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	kindFilter := stringFilter(req, "kind")
	idFilter := stringFilter(req, "id")
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}
	activeEpoch, hasEpoch, err := questionledgers.ActiveEpochTx(ctx, rc.Tx)
	if err != nil {
		return nil, err
	}
	basisKey, _ := questionledgers.CanonicalBasis(func(pk string) bool {
		return rc.canReadKind(recordrelations.Kind(pk))
	})
	if !hasEpoch {
		activeEpoch = ""
	}

	var out []recordrelations.TasksRow
	if (kindFilter == "" || kindFilter == "worker") && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readWorkerTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	if (kindFilter == "" || kindFilter == "scan") && rc.canReadKind(recordrelations.SessionKind) {
		rows, err := readScanTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

func readWorkerTasks(ctx context.Context, rc ReaderContext, sessionID, jobIDFilter, activeEpoch, permScope string) ([]recordrelations.TasksRow, error) {
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, sessionID, rc.isWorker(), jobIDFilter)
	if err != nil {
		return nil, err
	}
	now := rc.nowUTC()
	out := make([]recordrelations.TasksRow, 0, len(results))
	for _, r := range results {
		mapped, err := MapWorkerStatus(r.SummaryStatus)
		if err != nil {
			return nil, fmt.Errorf("map worker status for job %s: %w", r.JobID, err)
		}
		startedSeq, settledSeq, err := questionledgers.ReadTaskWatermarkTx(ctx, rc.Tx, r.JobID, sessionID, activeEpoch, permScope)
		if err != nil {
			return nil, err
		}
		settledSeq = settledBound(mapped.State, startedSeq, settledSeq)
		acc := int64(0)
		if r.Accounted {
			acc = 1
		}
		var runningMS *int64
		if mapped.State == TaskRunning && r.StartedAt != "" {
			if started, err := time.Parse(time.RFC3339Nano, r.StartedAt); err == nil {
				ms := max(int64(0), now.Sub(started.UTC()).Milliseconds())
				runningMS = &ms
			}
		}
		out = append(out, recordrelations.TasksRow{
			Id:         r.JobID,
			Kind:       "worker",
			State:      string(mapped.State),
			SubState:   optString(mapped.SubState),
			Outcome:    optString(string(mapped.Outcome)),
			ResultRef:  optString(r.ResultRef),
			Accounted:  &acc,
			StartedSeq: startedSeq,
			SettledSeq: settledSeq,
			RunningMs:  runningMS,
		})
	}
	return out, nil
}

// settledBound gives a finished task its settled_seq. One that finished before
// this epoch has no event in it, so nothing after its start belongs to it.
func settledBound(state TaskState, started int64, settled *int64) *int64 {
	if state != TaskDone {
		return nil
	}
	if settled == nil {
		return &started
	}
	return settled
}

// sessionScanPredicate selects the scans a session asked for. A scan another
// one replaced is no longer bound to the session, which was told it finished.
const sessionScanPredicate = `(EXISTS (
			SELECT 1 FROM session_scan_bindings ssb
			WHERE ssb.scan_id = cs.id AND ssb.session_id = ?
		) OR EXISTS (
			SELECT 1 FROM event_log e
			JOIN event_log_audience a ON a.global_seq = e.global_seq
			WHERE a.session_id = ? AND e.kind = 'scan_finished' AND e.task_id = cs.id
		))`

func readScanTasks(ctx context.Context, rc ReaderContext, sessionID, scanIDFilter, activeEpoch, permScope string) ([]recordrelations.TasksRow, error) {
	query := `
		SELECT DISTINCT cs.id, cs.status, COALESCE(cs.started_at, '')
		FROM code_scans cs
		WHERE ` + sessionScanPredicate
	args := []any{sessionID, sessionID}
	if scanIDFilter != "" {
		query += ` AND cs.id = ?`
		args = append(args, scanIDFilter)
	}
	query += ` ORDER BY cs.created_at ASC, cs.id ASC`

	rows, err := rc.Tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read scan tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	now := rc.nowUTC()
	var out []recordrelations.TasksRow
	for rows.Next() {
		var id, status, startedAt string
		if err := rows.Scan(&id, &status, &startedAt); err != nil {
			return nil, err
		}
		mapped, err := MapScanStatus(api.CodeScanStatus(status))
		if err != nil {
			return nil, fmt.Errorf("map scan status for %s: %w", id, err)
		}
		startedSeq, settledSeq, err := questionledgers.ReadTaskWatermarkTx(ctx, rc.Tx, id, sessionID, activeEpoch, permScope)
		if err != nil {
			return nil, err
		}
		settledSeq = settledBound(mapped.State, startedSeq, settledSeq)
		var resultRef *string
		if mapped.State == TaskDone {
			idCopy := id
			resultRef = &idCopy
		}
		var runningMS *int64
		if mapped.State == TaskRunning && startedAt != "" {
			if started, err := time.Parse(time.RFC3339Nano, startedAt); err == nil {
				ms := max(int64(0), now.Sub(started.UTC()).Milliseconds())
				runningMS = &ms
			}
		}
		out = append(out, recordrelations.TasksRow{
			Id:         id,
			Kind:       "scan",
			State:      string(mapped.State),
			SubState:   optString(mapped.SubState),
			Outcome:    optString(string(mapped.Outcome)),
			ResultRef:  resultRef,
			Accounted:  nil, // Scans have no accounting source.
			StartedSeq: startedSeq,
			SettledSeq: settledSeq,
			RunningMs:  runningMS,
		})
	}
	return out, rows.Err()
}

// ReadWorkerDetails computes worker_details rows inside rc.Tx.
func ReadWorkerDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.WorkerDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.canReadKind(recordrelations.CoordinationKind) {
		return nil, nil
	}
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, rc.sessionID(), rc.isWorker(), stringFilter(req, "id"))
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.WorkerDetailsRow, 0, len(results))
	for _, r := range results {
		out = append(out, recordrelations.WorkerDetailsRow{
			Id:              r.JobID,
			WorkerId:        r.WorkerID,
			Worker:          r.WorkerName,
			Round:           r.Round,
			Brief:           optString(r.Brief),
			ExecutionTarget: optString(r.ExecutionTarget),
			Disposition:     optString(r.Disposition),
			ShelveReason:    optString(r.ShelveReason),
			StartedAt:       optString(r.StartedAt),
			CompletedAt:     optString(r.CompletedAt),
			Turns:           r.Turns,
			ToolCalls:       r.ToolCalls,
		})
	}
	return out, nil
}

// ReadScanDetails computes scan_details rows inside rc.Tx for the requesting
// session only.
func ReadScanDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.ScanDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.canReadKind(recordrelations.SessionKind) {
		return nil, nil
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}
	query := `
		SELECT DISTINCT cs.id, COALESCE(cs.categories_json, '[]'),
		       COALESCE((SELECT COUNT(*) FROM scan_finding_entries sfe WHERE sfe.scan_id = cs.id), 0)
		FROM code_scans cs
		WHERE ` + sessionScanPredicate
	args := []any{sessionID, sessionID}
	if id := stringFilter(req, "id"); id != "" {
		query += ` AND cs.id = ?`
		args = append(args, id)
	}
	query += ` ORDER BY cs.created_at ASC, cs.id ASC`

	rows, err := rc.Tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read scan_details: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []recordrelations.ScanDetailsRow
	for rows.Next() {
		var id, cats string
		var findings int64
		if err := rows.Scan(&id, &cats, &findings); err != nil {
			return nil, err
		}
		f := findings
		out = append(out, recordrelations.ScanDetailsRow{
			Id:           id,
			Categories:   optString(cats),
			FindingCount: &f,
		})
	}
	return out, rows.Err()
}
