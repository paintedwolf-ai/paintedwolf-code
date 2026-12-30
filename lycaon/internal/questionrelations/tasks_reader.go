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
// permission scope, so withheld grants never leak watermarks.
func ReadTasks(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
	if rc.Tx == nil {
		return nil, nil, errors.New("questionrelations: read transaction required")
	}
	idFilter := stringFilter(req, "id")
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil, nil
	}
	activeEpoch, hasEpoch, err := questionledgers.ActiveEpochTx(ctx, rc.Tx)
	if err != nil {
		return nil, nil, err
	}
	basisKey := rc.eventBasis()
	if !hasEpoch {
		activeEpoch = ""
	}

	shown, withheld := rc.wantedKinds(taskKinds, stringFilter(req, "kind"))
	var out []recordrelations.TasksRow
	var unreadable []recordrelations.Incomplete
	if shown["worker"] {
		out, unreadable, err = readWorkerTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, nil, err
		}
	}
	if shown["scan"] {
		rows, gaps, err := readScanTasks(ctx, rc, sessionID, idFilter, activeEpoch, basisKey)
		if err != nil {
			return nil, nil, err
		}
		unreadable = append(unreadable, gaps...)
		out = append(out, rows...)
	}
	return out, gapsOfRead(withheld, unreadable, idFilter, len(out)), nil
}

func runningTime(state questionledgers.TaskState, raw string, now time.Time) (*int64, error) {
	if state != questionledgers.TaskRunning || raw == "" {
		return nil, nil
	}
	start, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return nil, err
	}
	ms := max(int64(0), now.Sub(start).Milliseconds())
	return &ms, nil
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

func readWorkerTasks(ctx context.Context, rc ReaderContext, sessionID, jobIDFilter, activeEpoch, permScope string) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, sessionID, rc.isWorker(), jobIDFilter)
	if err != nil {
		return nil, nil, err
	}
	carriesOn, err := readCarriesOn(ctx, rc, results)
	if err != nil {
		return nil, nil, err
	}
	var unreadable []recordrelations.Incomplete
	now := rc.nowUTC()
	out := make([]recordrelations.TasksRow, 0, len(results))
	for _, r := range results {
		mapped, err := questionledgers.MapWorkerStatus(r.JobStatus, r.ResultStatus)
		on, known := carriesOn[r.JobID]
		if err != nil || (mapped.State == questionledgers.TaskDone && !known) {
			unreadable = append(unreadable, unreadableRecord(r.JobID))
			continue
		}
		startedSeq, settledSeq, err := readTaskBounds(ctx, rc, r.JobID, activeEpoch, permScope, mapped.State)
		if err != nil {
			return nil, nil, err
		}
		var goesOn *int64
		if mapped.State == questionledgers.TaskDone {
			goesOn = new(int64)
			if on {
				*goesOn = 1
			}
		}
		acc := int64(0)
		if r.Accounted {
			acc = 1
		}
		runningMS, err := runningTime(mapped.State, r.StartedAt, now)
		if err != nil {
			unreadable = append(unreadable, unreadableRecord(r.JobID))
			continue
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
	return out, unreadable, nil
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

func readScanTasks(ctx context.Context, rc ReaderContext, sessionID, scanIDFilter, activeEpoch, permScope string) ([]recordrelations.TasksRow, []recordrelations.Incomplete, error) {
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
		return nil, nil, fmt.Errorf("read scan tasks: %w", err)
	}
	defer func() { _ = rows.Close() }()

	now := rc.nowUTC()
	var out []recordrelations.TasksRow
	var unreadable []recordrelations.Incomplete
	for rows.Next() {
		var id, status, startedAt string
		if err := rows.Scan(&id, &status, &startedAt); err != nil {
			return nil, nil, err
		}
		mapped, err := questionledgers.MapScanStatus(api.CodeScanStatus(status))
		if err != nil {
			return nil, nil, fmt.Errorf("map scan status for %s: %w", id, err)
		}
		startedSeq, settledSeq, err := readTaskBounds(ctx, rc, id, activeEpoch, permScope, mapped.State)
		if err != nil {
			return nil, nil, err
		}
		var resultRef *string
		if mapped.State == questionledgers.TaskDone {
			idCopy := id
			resultRef = &idCopy
		}
		runningMS, err := runningTime(mapped.State, startedAt, now)
		if err != nil {
			unreadable = append(unreadable, unreadableRecord(id))
			continue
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
	return out, unreadable, rows.Err()
}

// ReadWorkerDetails computes worker_details rows inside rc.Tx.
func ReadWorkerDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.WorkerDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.Reach.AllowedKind(recordrelations.CoordinationKind) {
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
	if !rc.Reach.AllowedKind(recordrelations.SessionKind) {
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
