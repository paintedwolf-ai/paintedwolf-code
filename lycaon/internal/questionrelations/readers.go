package questionrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// GuardFacts provides the host guard predicates that requirement readers
// evaluate inside the read snapshot.
type GuardFacts struct {
	// WorkerCycleIsIdle reports whether no worker is pending, running, or has
	// an undelivered outcome in sessionID. If nil, the reader computes it
	// directly from worker_jobs and worker_outcome_deliveries inside tx.
	WorkerCycleIsIdle func(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error)
	// HasPendingUserInput reports whether user input is waiting to be handled
	// in sessionID.
	HasPendingUserInput func(ctx context.Context, sessionID string) (bool, error)
}

// ReaderContext holds the pinned authority, clock, and read transaction for
// one statement evaluation. Every kind reader runs inside Tx so rows and
// revisions come from one snapshot.
type ReaderContext struct {
	Tx     *sql.Tx
	Reach  recordrelations.Reach
	Guards GuardFacts
	Now    func() time.Time
	// ElapsedSince, when non-zero, is the subscription's stored registration
	// or last-fire instant for elapsed.ms. Zero means a one-shot read (ms = 0).
	ElapsedSince time.Time
	// DefaultZone is the resolved IANA zone name for calendar reads without a
	// zone constraint. Empty or "Local" falls back to "UTC".
	DefaultZone string
}

func (rc ReaderContext) nowUTC() time.Time {
	if rc.Now != nil {
		return rc.Now().UTC()
	}
	return time.Now().UTC()
}

func (rc ReaderContext) sessionID() string {
	return strings.TrimSpace(rc.Reach.Topology.SessionID)
}

func (rc ReaderContext) isWorker() bool {
	return rc.Reach.Topology.IsWorker
}

func (rc ReaderContext) canReadKind(kind recordrelations.Kind) bool {
	return rc.Reach.AllowedKind(kind)
}

// BindReaders attaches all SD22 computed question, detail, and time relation
// readers to readers using the provided factory that opens/returns the active
// ReaderContext for the statement.
func BindReaders(readers *recordrelations.Readers, getCtx func(context.Context) (ReaderContext, error)) {
	if readers == nil || getCtx == nil {
		return
	}
	readers.Tasks = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.TasksRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadTasks(ctx, rc, req)
	}
	readers.Events = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.EventsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadEvents(ctx, rc, req)
	}
	readers.Requirements = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.RequirementsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadRequirements(ctx, rc, req)
	}
	readers.WorkerDetails = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.WorkerDetailsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadWorkerDetails(ctx, rc, req)
	}
	readers.ScanDetails = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ScanDetailsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadScanDetails(ctx, rc, req)
	}
	readers.DecisionDetails = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.DecisionDetailsRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadDecisionDetails(ctx, rc, req)
	}
	readers.Elapsed = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.ElapsedRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadElapsed(rc), nil
	}
	readers.Calendar = func(ctx context.Context, req recordrelations.Request) ([]recordrelations.CalendarRow, error) {
		rc, err := getCtx(ctx)
		if err != nil {
			return nil, err
		}
		return ReadCalendar(rc, req)
	}
}

// ReadTasks computes tasks rows inside rc.Tx with kind and id pushdown.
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

	var out []recordrelations.TasksRow
	if (kindFilter == "" || kindFilter == "worker") && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readWorkerTasks(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	if (kindFilter == "" || kindFilter == "scan") && rc.canReadKind(recordrelations.SessionKind) {
		rows, err := readScanTasks(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

func readWorkerTasks(ctx context.Context, rc ReaderContext, sessionID, jobIDFilter string) ([]recordrelations.TasksRow, error) {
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
		startedSeq, settledSeq, err := taskEventSeqBoundsTx(ctx, rc.Tx, sessionID, r.JobID, mapped.State == TaskDone)
		if err != nil {
			return nil, err
		}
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

func readScanTasks(ctx context.Context, rc ReaderContext, sessionID, scanIDFilter string) ([]recordrelations.TasksRow, error) {
	query := `
		SELECT DISTINCT cs.id, cs.status, COALESCE(cs.started_at, ''), COALESCE(cs.completed_at, '')
		FROM session_scan_bindings ssb
		JOIN code_scans cs ON cs.id = ssb.scan_id
		WHERE ssb.session_id = ?`
	args := []any{sessionID}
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
		var id, status, startedAt, completedAt string
		if err := rows.Scan(&id, &status, &startedAt, &completedAt); err != nil {
			return nil, err
		}
		mapped, err := MapScanStatus(api.CodeScanStatus(status))
		if err != nil {
			return nil, fmt.Errorf("map scan status for %s: %w", id, err)
		}
		startedSeq, settledSeq, err := taskEventSeqBoundsTx(ctx, rc.Tx, sessionID, id, mapped.State == TaskDone)
		if err != nil {
			return nil, err
		}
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

func taskEventSeqBoundsTx(ctx context.Context, tx *sql.Tx, sessionID, taskID string, done bool) (int64, *int64, error) {
	var minSeq, maxSeq sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT MIN(s.seq), MAX(CASE WHEN e.kind IN ('worker_finished', 'scan_finished') THEN s.seq END)
		FROM event_log_session_seq s
		JOIN event_log e ON e.global_seq = s.global_seq
		WHERE s.session_id = ? AND e.task_id = ?`,
		sessionID, taskID,
	).Scan(&minSeq, &maxSeq)
	if err != nil {
		return 0, nil, err
	}
	var started int64
	if minSeq.Valid {
		started = minSeq.Int64
	}
	var settled *int64
	if done && maxSeq.Valid {
		v := maxSeq.Int64
		settled = &v
	}
	return started, settled, nil
}

// ReadEvents reads the reading session's gapless per-session events from
// event_log inside rc.Tx, filtering out kinds outside the reader's permission.
func ReadEvents(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.EventsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}
	kindFilter := stringFilter(req, "kind")
	epochFilter := stringFilter(req, "epoch")

	query := `
		SELECT s.seq, s.epoch, e.kind, e.task_id, e.requirement_id,
		       e.task_outcome, e.requirement_state, e.reason
		FROM event_log_session_seq s
		JOIN event_log e ON e.global_seq = s.global_seq
		WHERE s.session_id = ?`
	args := []any{sessionID}
	if kindFilter != "" {
		query += ` AND e.kind = ?`
		args = append(args, kindFilter)
	}
	if epochFilter != "" {
		query += ` AND s.epoch = ?`
		args = append(args, epochFilter)
	}
	query += ` ORDER BY s.seq ASC`

	rows, err := rc.Tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []recordrelations.EventsRow
	for rows.Next() {
		var seq int64
		var epoch, kind string
		var taskID, reqID, taskOutcome, reqState, reason sql.NullString
		if err := rows.Scan(&seq, &epoch, &kind, &taskID, &reqID, &taskOutcome, &reqState, &reason); err != nil {
			return nil, err
		}
		if spec, ok := EventKinds[kind]; ok && !rc.canReadKind(spec.PermissionKind) {
			continue
		}
		out = append(out, recordrelations.EventsRow{
			Seq:              seq,
			Epoch:            epoch,
			Kind:             kind,
			TaskId:           nullStrPtr(taskID),
			RequirementId:    nullStrPtr(reqID),
			TaskOutcome:      nullStrPtr(taskOutcome),
			RequirementState: nullStrPtr(reqState),
			Reason:           nullStrPtr(reason),
		})
	}
	return out, rows.Err()
}

// ReadRequirements computes requirements rows inside rc.Tx with kind and id
// pushdown.
func ReadRequirements(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.RequirementsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	sessionID := rc.sessionID()
	if sessionID == "" {
		return nil, nil
	}
	kindFilter := stringFilter(req, "kind")
	idFilter := stringFilter(req, "id")

	var out []recordrelations.RequirementsRow

	// 1. workers_idle (coordinator only, always present)
	if (kindFilter == "" || kindFilter == "workers_idle") && !rc.isWorker() && rc.canReadKind(recordrelations.CoordinationKind) {
		id := "workers_idle:" + sessionID
		if idFilter == "" || idFilter == id {
			row, err := readWorkersIdleRequirement(ctx, rc, sessionID, id)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}

	// 2. scans_settled (coordinator and worker, always present, per-session)
	if (kindFilter == "" || kindFilter == "scans_settled") && rc.canReadKind(recordrelations.SessionKind) {
		id := "scans_settled:" + sessionID
		if idFilter == "" || idFilter == id {
			row, err := readScansSettledRequirement(ctx, rc, sessionID, id)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}

	// 3. user_input (coordinator only, always present)
	if (kindFilter == "" || kindFilter == "user_input") && !rc.isWorker() && rc.canReadKind(recordrelations.CoordinationKind) {
		id := "user_input:" + sessionID
		if idFilter == "" || idFilter == id {
			row, err := readUserInputRequirement(ctx, rc, sessionID, id)
			if err != nil {
				return nil, err
			}
			out = append(out, row)
		}
	}

	// 4. decision (coordinator sees all; worker sees own)
	if (kindFilter == "" || kindFilter == "decision") && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readDecisionRequirements(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}

	// 5. promotion (coordinator only)
	if (kindFilter == "" || kindFilter == "promotion") && !rc.isWorker() && rc.canReadKind(recordrelations.CoordinationKind) {
		rows, err := readPromotionRequirements(ctx, rc, sessionID, idFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}

	return out, nil
}

func readWorkersIdleRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	var idle bool
	var err error
	if rc.Guards.WorkerCycleIsIdle != nil {
		idle, err = rc.Guards.WorkerCycleIsIdle(ctx, rc.Tx, sessionID)
	} else {
		idle, err = computeWorkerCycleIsIdleTx(ctx, rc.Tx, sessionID)
	}
	if err != nil {
		return recordrelations.RequirementsRow{}, err
	}
	state, reason := string(ReqOpen), "workers_running"
	if idle {
		state, reason = string(ReqMet), "idle"
	}
	return recordrelations.RequirementsRow{
		Id:     id,
		Kind:   "workers_idle",
		State:  state,
		Reason: optString(reason),
	}, nil
}

// computeWorkerCycleIsIdleTx checks worker_jobs and worker_outcome_deliveries
// inside tx: idle when no worker job is active and no terminal job lacks a
// delivery acknowledgement.
func computeWorkerCycleIsIdleTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var busyCount int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM worker_jobs j
		LEFT JOIN worker_outcome_deliveries d ON d.worker_job_id = j.id
		WHERE j.parent_session_id = ?
		  AND (
		      j.status IN ('pending', 'running', 'waiting', 'held', 'open')
		      OR (j.status IN ('completed', 'complete', 'failed', 'partial', 'canceled') AND d.worker_job_id IS NULL)
		  )`,
		sessionID,
	).Scan(&busyCount)
	if err != nil {
		return false, fmt.Errorf("compute workers_idle: %w", err)
	}
	return busyCount == 0, nil
}

func readScansSettledRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	var openScans int
	err := rc.Tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM session_scan_bindings ssb
		JOIN code_scans cs ON cs.id = ssb.scan_id
		WHERE ssb.session_id = ? AND cs.status IN ('pending', 'running')`,
		sessionID,
	).Scan(&openScans)
	if err != nil {
		return recordrelations.RequirementsRow{}, fmt.Errorf("compute scans_settled: %w", err)
	}
	state, reason := string(ReqMet), "settled"
	if openScans > 0 {
		state, reason = string(ReqOpen), "scans_running"
	}
	return recordrelations.RequirementsRow{
		Id:     id,
		Kind:   "scans_settled",
		State:  state,
		Reason: optString(reason),
	}, nil
}

func readUserInputRequirement(ctx context.Context, rc ReaderContext, sessionID, id string) (recordrelations.RequirementsRow, error) {
	pending := false
	if rc.Guards.HasPendingUserInput != nil {
		var err error
		pending, err = rc.Guards.HasPendingUserInput(ctx, sessionID)
		if err != nil {
			return recordrelations.RequirementsRow{}, err
		}
	}
	state := string(ReqMet)
	var reason *string
	if pending {
		state = string(ReqOpen)
		reason = optString("pending_input")
	}
	return recordrelations.RequirementsRow{
		Id:      id,
		Kind:    "user_input",
		Subject: optString(sessionID),
		State:   state,
		Reason:  reason,
	}, nil
}

func readDecisionRequirements(ctx context.Context, rc ReaderContext, sessionID, idFilter string) ([]recordrelations.RequirementsRow, error) {
	decisions, err := questionledgers.ListDecisionsTx(ctx, rc.Tx, sessionID, rc.isWorker(), idFilter)
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.RequirementsRow, 0, len(decisions))
	for _, d := range decisions {
		var state RequirementState
		var reason string
		switch d.LatestState {
		case questionledgers.DecisionAnswered:
			state, reason = ReqMet, "answered"
		case questionledgers.DecisionCleared:
			state, reason = ReqVoid, "cleared"
		default:
			state, reason = ReqOpen, "awaiting_answer"
		}
		out = append(out, recordrelations.RequirementsRow{
			Id:      d.DecisionID,
			Kind:    "decision",
			Subject: optString(d.JobID),
			State:   string(state),
			Reason:  optString(reason),
		})
	}
	return out, nil
}

func readPromotionRequirements(ctx context.Context, rc ReaderContext, sessionID, idFilter string) ([]recordrelations.RequirementsRow, error) {
	results, err := workerrecords.ReadWorkerResultsTx(ctx, rc.Tx, sessionID, false, "")
	if err != nil {
		return nil, err
	}
	var out []recordrelations.RequirementsRow
	for _, r := range results {
		if r.ResultRef == "" {
			continue
		}
		state, reason, ok := MapPromotionState(r.MergeStatus, r.ChangeState)
		if !ok {
			continue
		}
		id := "promotion:" + r.ResultRef
		if idFilter != "" && idFilter != id {
			continue
		}
		out = append(out, recordrelations.RequirementsRow{
			Id:      id,
			Kind:    "promotion",
			Subject: optString(r.ResultRef),
			State:   string(state),
			Reason:  optString(reason),
		})
	}
	return out, nil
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
		FROM session_scan_bindings ssb
		JOIN code_scans cs ON cs.id = ssb.scan_id
		WHERE ssb.session_id = ?`
	args := []any{sessionID}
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

// ReadDecisionDetails computes decision_details rows inside rc.Tx.
func ReadDecisionDetails(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.DecisionDetailsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.canReadKind(recordrelations.CoordinationKind) {
		return nil, nil
	}
	decisions, err := questionledgers.ListDecisionsTx(ctx, rc.Tx, rc.sessionID(), rc.isWorker(), stringFilter(req, "id"))
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.DecisionDetailsRow, 0, len(decisions))
	for _, d := range decisions {
		out = append(out, recordrelations.DecisionDetailsRow{
			Id:           d.DecisionID,
			Question:     d.Question,
			Options:      optString(d.OptionsJSON),
			BlockerClass: optString(d.BlockerClass),
			ArtifactIds:  optString(d.ArtifactIDsJSON),
			RetryOf:      optString(d.RetryOf),
		})
	}
	return out, nil
}

func stringFilter(req recordrelations.Request, col string) string {
	if req.Equal == nil {
		return ""
	}
	v, ok := req.Equal[col]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return ""
	}
	return strings.TrimSpace(s)
}

func optString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nullStrPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}
