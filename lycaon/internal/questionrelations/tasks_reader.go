package questionrelations

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// ReadTasks computes tasks rows inside rc.Tx with kind and id pushdown.
// Watermarks (started_seq, settled_seq) come from durable task_event_watermarks
// captured at actual start and settlement in the active epoch and reader's
// permission scope, so withheld grants never leak watermarks.
func ReadTasks(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
	if rc.Tx == nil {
		return nil, nil, errors.New("questionrelations: read transaction required")
	}
	kindFilter := stringFilter(req, "kind")
	idFilter := stringFilter(req, "id")
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil, nil
	}
	activeEpoch, hasEpoch, err := questionledgers.ActiveEpochTx(ctx, rc.Tx)
	if err != nil {
		return nil, nil, err
	}
	basisKey, _ := questionledgers.CanonicalBasis(func(pk string) bool {
		return rc.canReadKind(recordrelations.Kind(pk))
	})
	if !hasEpoch {
		activeEpoch = ""
	}

	var (
		out  []recordrelations.TasksRow
		gaps []recordrelations.Incomplete
	)
	if (kindFilter == "" || kindFilter == "worker") && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readWorkerTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, rows...)
	}
	if (kindFilter == "" || kindFilter == "scan") && rc.canReadKind(recordrelations.SessionKind) {
		rows, err := readScanTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, rows...)
	}
	if (kindFilter == "" || kindFilter == questionledgers.TaskKindProcess) && rc.canReadKind(recordrelations.SessionKind) {
		rows, unsettled, err := readProcessTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, nil, err
		}
		out, gaps = append(out, rows...), unsettled
	}
	return out, gaps, nil
}

// readTaskBounds places a task in the reader's event sequence. An unfinished
// task with no recorded start began before every event of the epoch. A finished
// one ended before the ledger could record it, so its bounds are unknown and
// both read NULL.
func readTaskBounds(ctx context.Context, rc ReaderContext, taskID, epoch, permScope string, state questionledgers.TaskState) (started, settled *int64, err error) {
	bounds, recorded, err := questionledgers.ReadTaskBoundsTx(ctx, rc.Tx, taskID, rc.sessionID(), epoch, permScope)
	if err != nil {
		return nil, nil, err
	}
	if state != questionledgers.TaskDone {
		return &bounds.Started, nil, nil
	}
	if !recorded {
		return nil, nil, nil
	}
	return &bounds.Started, bounds.Settled, nil
}

func readWorkerTasks(ctx context.Context, rc ReaderContext, sessionID, jobIDFilter, activeEpoch, permScope string) ([]recordrelations.TasksRow, error) {
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, sessionID, rc.isWorker(), jobIDFilter)
	if err != nil {
		return nil, err
	}
	carriesOn, err := readCarriesOn(ctx, rc, results)
	if err != nil {
		return nil, err
	}
	now := rc.nowUTC()
	out := make([]recordrelations.TasksRow, 0, len(results))
	for _, r := range results {
		mapped, err := questionledgers.MapWorkerStatus(r.JobStatus, r.ResultStatus)
		if err != nil {
			return nil, fmt.Errorf("map worker status for job %s: %w", r.JobID, err)
		}
		startedSeq, settledSeq, err := readTaskBounds(ctx, rc, r.JobID, activeEpoch, permScope, mapped.State)
		if err != nil {
			return nil, err
		}
		var goesOn *int64
		if mapped.State == questionledgers.TaskDone {
			on, known := carriesOn[r.JobID]
			if !known {
				return nil, fmt.Errorf("finished job %s has no standing", r.JobID)
			}
			goesOn = new(int64)
			if on {
				*goesOn = 1
			}
		}
		acc := int64(0)
		if r.Accounted {
			acc = 1
		}
		var runningMS *int64
		if mapped.State == questionledgers.TaskRunning && r.StartedAt != "" {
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
			CarriesOn:  goesOn,
			StartedSeq: startedSeq,
			SettledSeq: settledSeq,
			RunningMs:  runningMS,
		})
	}
	return out, nil
}

// readCarriesOn asks the host's one derivation about every job read, in the
// transaction that read them.
func readCarriesOn(ctx context.Context, rc ReaderContext, results []workerrecords.WorkerResultRow) (map[string]bool, error) {
	if len(results) == 0 {
		return nil, nil
	}
	if rc.Guards.ResultCarriesOn == nil {
		return nil, fmt.Errorf("%w: ResultCarriesOn", ErrGuardUnavailable)
	}
	ids := make([]string, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.JobID)
	}
	return rc.Guards.ResultCarriesOn(ctx, rc.Tx, ids)
}

// sessionScanPredicate selects the scans a session asked for. A scan that
// another one replaced is no longer bound to the session, but keeps the bounds
// recorded for it.
const sessionScanPredicate = `cs.id IN (
			SELECT scan_id FROM session_scan_bindings WHERE session_id = ?
			UNION
			SELECT task_id FROM task_event_watermarks WHERE session_id = ? AND task_kind = 'scan'
		)`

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
		mapped, err := questionledgers.MapScanStatus(api.CodeScanStatus(status))
		if err != nil {
			return nil, fmt.Errorf("map scan status for %s: %w", id, err)
		}
		startedSeq, settledSeq, err := readTaskBounds(ctx, rc, id, activeEpoch, permScope, mapped.State)
		if err != nil {
			return nil, err
		}
		var resultRef *string
		if mapped.State == questionledgers.TaskDone {
			idCopy := id
			resultRef = &idCopy
		}
		var runningMS *int64
		if mapped.State == questionledgers.TaskRunning && startedAt != "" {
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

// readProcessTasks reads the commands the session started. They have no result
// of their own and no accounting source. An end the database does not hold yet
// is a gap of its row.
func readProcessTasks(ctx context.Context, rc ReaderContext, sessionID, handleFilter, activeEpoch, permScope string) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
	tasks, err := processruns.Tasks(ctx, processruns.Moment{Tx: rc.Tx, Live: rc.Commands}, sessionID, handleFilter)
	if err != nil {
		return nil, nil, err
	}
	now := rc.nowUTC()
	var gaps []recordrelations.Incomplete
	out := make([]recordrelations.TasksRow, 0, len(tasks))
	for _, task := range tasks {
		startedSeq, settledSeq, err := readTaskBounds(ctx, rc, task.ID, activeEpoch, permScope, task.State)
		if err != nil {
			return nil, nil, err
		}
		row := recordrelations.TasksRow{
			Id:             task.ID,
			Kind:           questionledgers.TaskKindProcess,
			State:          string(task.State),
			SubState:       optString(string(task.SubState)),
			Outcome:        optString(string(task.Outcome)),
			CurrentAttempt: new(int64(task.CurrentAttempt)),
			StartedSeq:     startedSeq,
			SettledSeq:     settledSeq,
		}
		if task.State == questionledgers.TaskRunning {
			row.RunningMs = new(max(int64(0), now.Sub(task.StartedAt).Milliseconds()))
		}
		if task.Unrecorded {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: task.ID, Count: 1})
		}
		out = append(out, row)
	}
	return out, gaps, nil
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
			ReviewOf:        optString(r.ReviewOf),
			RootId:          optString(r.RootID),
			WorkflowRunId:   optString(r.WorkflowRunID),
			WorkflowPhase:   optString(r.WorkflowPhase),
			WorkflowWorkId:  optString(r.WorkflowWorkID),
			SpawnReason:     optString(r.SpawnReason),
			Turns:           r.Turns,
			ToolCalls:       r.ToolCalls,
			ExecutionTarget: optString(r.ExecutionTarget),
			Disposition:     optString(r.Disposition),
			ShelveReason:    optString(r.ShelveReason),
			StartedAt:       optString(r.StartedAt),
			CompletedAt:     optString(r.CompletedAt),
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
		       CASE WHEN fs.id IS NOT NULL THEN
		           (SELECT COUNT(*) FROM scan_finding_entries e WHERE e.finding_set_id = fs.id)
		       END
		FROM code_scans cs
		LEFT JOIN scan_run_facts f ON f.scan_id = cs.id
		LEFT JOIN scan_finding_sets fs ON fs.id = f.finding_set_id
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
		var findings *int64
		if err := rows.Scan(&id, &cats, &findings); err != nil {
			return nil, err
		}
		out = append(out, recordrelations.ScanDetailsRow{
			Id:           id,
			Categories:   optString(cats),
			FindingCount: findings,
		})
	}
	return out, rows.Err()
}
