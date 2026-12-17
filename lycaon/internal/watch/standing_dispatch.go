package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *StandingEngine) DispatchProjectRuns(ctx context.Context, projectID string) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(projectID) == "" {
		return nil
	}
	e.mu.RLock()
	recovering := e.recovering
	e.mu.RUnlock()
	if recovering {
		return nil
	}
	projectID = strings.TrimSpace(projectID)
	rows, err := e.store.db.QueryContext(ctx, `SELECT run_id,scheduled_for,created_at FROM watch_runs WHERE project_id=? AND status IN ('pending','queued') AND reserved_at IS NULL`, projectID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type dueRun struct {
		id                 string
		scheduled, created time.Time
	}
	var due []dueRun
	for rows.Next() {
		var run dueRun
		var scheduled, created string
		if err := rows.Scan(&run.id, &scheduled, &created); err != nil {
			return err
		}
		if run.scheduled, err = time.Parse(time.RFC3339Nano, scheduled); err != nil {
			return err
		}
		if run.created, err = time.Parse(time.RFC3339Nano, created); err != nil {
			return err
		}
		due = append(due, run)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	slices.SortFunc(due, func(a, b dueRun) int {
		if n := a.scheduled.Compare(b.scheduled); n != 0 {
			return n
		}
		if n := a.created.Compare(b.created); n != 0 {
			return n
		}
		return strings.Compare(a.id, b.id)
	})
	var failures []error
	for _, r := range due {
		if err := tryDispatchOneStandingRun(ctx, e, projectID, r.id, e.store.clock.Now()); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func tryDispatchOneStandingRun(ctx context.Context, e *StandingEngine, projectID, runID string, now time.Time) error {
	run, err := getWatchRunByID(ctx, e.store, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || (run.Status != RunPending && run.Status != RunQueued) {
		return err
	}
	sw, err := e.Get(ctx, projectID, run.WatchID)
	if err != nil {
		return err
	}
	if sw.State != StateEnabled && !(strings.HasPrefix(run.RunKey, "manual:") && sw.State == StatePaused) {
		return nil
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return err
	}
	if sw.Target.Kind == api.StandingWatchTargetKindExistingChat {
		exists, busy, err := checkSessionTarget(ctx, e, projectID, sw.Target.SessionID)
		if err != nil {
			return err
		}
		if !exists {
			return suspendStanding(ctx, e, sw, AuthorityReasonTargetUnavailable)
		}
		if busy {
			return nil
		}
	}
	auth, err := ProjectAuthority(ctx, e.store.db, projectID)
	if err != nil {
		return err
	}
	sw.Authority = auth
	_, model, _ := lookupProjectDefaults(ctx, e, auth.RootPaths)
	resolved, err := resolveStandingExecution(ctx, e, sw, model)
	if err != nil {
		var unpriced *SpendUnenforceableError
		var invalid *ValidationError
		if errors.As(err, &unpriced) || errors.As(err, &invalid) {
			return errors.Join(err, settleStandingRunByID(ctx, e, runID, run.SessionID, RunFailed, now))
		}
		return err
	}
	reserved, err := reserveStandingRun(ctx, e, resolved, run)
	if err != nil || !reserved {
		return err
	}
	if resolved.Target.Kind == api.StandingWatchTargetKindExistingChat {
		run.SessionID = resolved.Target.SessionID
	}
	run.Status = RunQueued
	dispatcher := e.callbacks().RunDispatcher
	if dispatcher == nil {
		return e.RequeueBusyRunByID(ctx, runID)
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return errors.Join(err, e.RequeueBusyRunByID(ctx, runID))
	}
	out, err := dispatcher(ctx, resolved, run, BuildStandingRunPrompt(resolved, run))
	if out.BusyRetry || errors.Is(err, ErrStandingBusy) {
		return e.RequeueBusyRunByID(ctx, runID)
	}
	if out.ModelUnavailable || err != nil {
		status := RunFailed
		var cap *DailyCapReachedError
		if errors.As(err, &cap) {
			status = RunSkippedDailyCap
		}
		if errors.Is(err, ErrStandingWithdrawn) || errors.Is(err, ErrSessionStopped) {
			status = RunCanceled
		}
		settled := settleStandingRunByID(ctx, e, runID, run.SessionID, status, now)
		var invalid *ValidationError
		if errors.As(err, &invalid) {
			return errors.Join(err, settled)
		}
		return settled
	}
	return nil
}

// BuildStandingRunPrompt formats the provenance header and stored prompt for a standing-watch run.
func BuildStandingRunPrompt(sw StandingWatch, run WatchRun) string {
	var detail map[string]any
	_ = json.Unmarshal(run.ConditionDetail, &detail)
	trigger := summarizeRunConditionDetail(detail, run.ScheduledFor)
	header := fmt.Sprintf("[standing-watch run · watch_id=%s · name=%q · run_id=%s · owner=%s · trigger=%s",
		sw.WatchID, sw.Name, run.RunID, sw.OwnerPersonID, trigger)
	if run.MissedCount > 0 {
		header += fmt.Sprintf(" · missed_runs=%d", run.MissedCount)
	}
	header += "]\nDo the stored task and report the outcome briefly. To propose a change to this standing watch, call watch with standing.replaces set to watch_id.\n\n"
	prompt := run.PromptSnapshot
	if strings.TrimSpace(prompt) == "" {
		prompt = sw.Prompt
	}
	return header + prompt
}

func summarizeRunConditionDetail(detail map[string]any, scheduledFor time.Time) string {
	switch detail["kind"] {
	case "git_ref":
		ref, _ := detail["ref"].(string)
		return "git_ref:" + ref
	case "file_change":
		p, _ := detail["path"].(string)
		return "file_change:" + p
	case "manual":
		return "run_now"
	default:
		if s, ok := detail["scheduled_for"].(string); ok && s != "" {
			return "timer:" + s
		}
		return "timer:" + scheduledFor.UTC().Format(time.RFC3339Nano)
	}
}

// LinkRunSessionTx binds a new chat to its immutable reservation. The host
// inserts the session and this provenance in a single transaction.
func (e *StandingEngine) LinkRunSessionTx(ctx context.Context, tx *sql.Tx, runID, sessionID string) error {
	var snapshot string
	err := tx.QueryRowContext(ctx, `UPDATE watch_runs SET session_id=?,created_session_id=?
 WHERE run_id=? AND status='queued' AND reserved_at IS NOT NULL AND session_id IS NULL AND created_session_id IS NULL
 AND EXISTS(SELECT 1 FROM sessions s WHERE s.id=? AND s.project_id=watch_runs.project_id)
 RETURNING execution_json`, sessionID, sessionID, runID, sessionID).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrStandingWithdrawn
	}
	if err != nil {
		return err
	}
	var sw StandingWatch
	if err := json.Unmarshal([]byte(snapshot), &sw); err != nil {
		return err
	}
	if sw.Target.Kind != api.StandingWatchTargetKindNewChat {
		return ErrStandingWithdrawn
	}
	if err := e.verifyRunTargetTx(ctx, tx, sw); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO standing_watch_chat_provenance(session_id,project_id,watch_id,watch_name,run_id,created_at) VALUES(?,?,?,?,?,?)`, sessionID, sw.ProjectID, sw.WatchID, sw.Name, runID, e.store.clock.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return err
	}
	return publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, sessionID, sw.WatchID, runID, sw.Revision)
}

func (e *StandingEngine) MarkWaitingForOwner(ctx context.Context, sessionID string) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	var runID string
	err := e.store.db.QueryRowContext(ctx,
		`SELECT run_id FROM watch_runs WHERE session_id = ? AND status = 'running' LIMIT 1`,
		sessionID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.MarkWaitingForOwnerByID(ctx, runID, sessionID, "")
}

func (e *StandingEngine) MarkWaitingForOwnerByID(ctx context.Context, runID, sessionID, checkpointID string) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(runID) == "" {
		return nil
	}
	runID = strings.TrimSpace(runID)
	sessionID = strings.TrimSpace(sessionID)
	run, err := getWatchRunByID(ctx, e.store, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || run.Status != RunRunning {
		return err
	}
	if sessionID == "" {
		sessionID = run.SessionID
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE watch_runs
		 SET status='waiting_for_owner', checkpoint_id=NULLIF(?,'')
 WHERE run_id=? AND status='running' AND session_id=?`, checkpointID, runID, sessionID)
	if err != nil {
		return err
	}
	if n, rErr := res.RowsAffected(); rErr != nil || n == 0 {
		return rErr
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", run.ProjectID, sessionID, run.WatchID, runID, 0); err != nil {
		return err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	e.notifyRunCapacity(run.ProjectID)
	_ = dispatchStandingOrRetry(ctx, e, run.ProjectID)
	return nil
}

func (e *StandingEngine) MarkResumed(ctx context.Context, sessionID string) error {
	return e.resumeRun(ctx, "", sessionID)
}

func (e *StandingEngine) resumeRun(ctx context.Context, expected, sessionID string) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var runID, watchID, projectID, owner string
	err = tx.QueryRowContext(ctx, `SELECT run_id, watch_id, project_id, COALESCE(json_extract(execution_json,'$.owner_person_id'),'')
 FROM watch_runs WHERE session_id=? AND status='waiting_for_owner' AND (?='' OR run_id=?)`, sessionID, expected, expected).Scan(&runID, &watchID, &projectID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		if expected != "" {
			return ErrStandingWithdrawn
		}
		return nil
	}
	if err != nil {
		return err
	}
	if err := requireActor(ctx, tx, projectID, owner, watchID); err != nil {
		return err
	}
	if stopped, err := isStoppedTx(ctx, tx, sessionID); err != nil {
		return err
	} else if stopped || isTreeStopping(e.store, sessionID) {
		return ErrSessionStopped
	}
	if full, err := projectAtCapacityTx(ctx, tx, projectID); err != nil {
		return err
	} else if full {
		return ErrStandingBusy
	}
	res, err := tx.ExecContext(ctx, "UPDATE watch_runs SET status = 'running',checkpoint_id=NULL WHERE run_id = ? AND session_id=? AND status = 'waiting_for_owner'", runID, sessionID)
	if err != nil {
		return err
	}
	if n, rErr := res.RowsAffected(); rErr != nil || n == 0 {
		return rErr
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", projectID, sessionID, watchID, runID, 0); err != nil {
		return err
	}
	return commitStandingTx(e, tx)
}

func (e *StandingEngine) SettleRun(ctx context.Context, sessionID string, status WatchRunStatus) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	var runID string
	err := e.store.db.QueryRowContext(ctx,
		`SELECT run_id FROM watch_runs WHERE session_id = ? AND status IN ('running', 'waiting_for_owner') ORDER BY created_at DESC LIMIT 1`,
		strings.TrimSpace(sessionID)).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		var pid string
		if e.store.db.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, strings.TrimSpace(sessionID)).Scan(&pid) == nil && pid != "" {
			return e.DispatchProjectRuns(ctx, pid)
		}
		return nil
	}
	if err != nil {
		return err
	}
	return settleStandingRunByID(ctx, e, runID, sessionID, status, e.store.clock.Now())
}

func (e *StandingEngine) SettleRunByID(ctx context.Context, runID, sessionID string, status WatchRunStatus) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(runID) == "" {
		return nil
	}
	return settleStandingRunByID(ctx, e, strings.TrimSpace(runID), strings.TrimSpace(sessionID), status, e.store.clock.Now())
}

func settleStandingRunByID(ctx context.Context, e *StandingEngine, runID, sessionID string, status WatchRunStatus, now time.Time) error {
	run, err := getWatchRunByID(ctx, e.store, runID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || (run.Status != RunRunning && run.Status != RunWaitingForOwner && run.Status != RunPending && run.Status != RunQueued) {
		return err
	}

	nowStr := now.UTC().Format(time.RFC3339Nano)
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if run.Status == RunQueued && status == RunFailed {
		if suspended, err := e.suspendFailedReservationTx(ctx, tx, runID); suspended || err != nil {
			return err
		}
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE watch_runs
		 SET status = ?,reserved_at=NULL, session_id = CASE WHEN ? != '' THEN ? ELSE session_id END, ended_at = ?
		 WHERE run_id = ? AND status IN ('pending', 'queued', 'running', 'waiting_for_owner') AND (?='' OR session_id IS NULL OR session_id=?)`,
		string(status), strings.TrimSpace(sessionID), strings.TrimSpace(sessionID), nowStr, runID, sessionID, sessionID)
	if err != nil {
		return err
	}
	if n, rErr := res.RowsAffected(); rErr != nil || n == 0 {
		return rErr
	}

	var generation int
	if err := tx.QueryRowContext(ctx, "SELECT config_generation FROM watch_runs WHERE run_id=?", runID).Scan(&generation); err != nil {
		return err
	}
	sw, err := getStandingWatch(ctx, tx, run.ProjectID, run.WatchID, now)
	var unknown *UnknownHandleError
	if err != nil && !errors.As(err, &unknown) && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	pausedByFailures, completedOneShot, nextRev := false, false, sw.Revision
	if err == nil && generation == sw.Revision {
		switch status {
		case RunCompleted:
			if _, err := tx.ExecContext(ctx,
				`UPDATE standing_watch_settings SET consecutive_failures = 0, last_outcome = 'completed',
				 gate_baseline_json = COALESCE(NULLIF(?, ''), gate_baseline_json) WHERE watch_id = ?`,
				run.GateSnapshot, run.WatchID); err != nil {
				return err
			}
			if sw.Target.Kind == api.StandingWatchTargetKindNewChat && strings.TrimSpace(sessionID) != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE sessions SET seen_at = NULL WHERE id = ?`, strings.TrimSpace(sessionID)); err != nil {
					return err
				}
			}
		case RunFailed, RunFenced:
			newFails := sw.ConsecutiveFailures + 1
			if _, err := tx.ExecContext(ctx, `UPDATE standing_watch_settings SET consecutive_failures = ?, last_outcome = ? WHERE watch_id = ?`, newFails, string(status), run.WatchID); err != nil {
				return err
			}
			if newFails >= MaxConsecutiveFailures && sw.State == StateEnabled && !isAtOnlyStandingWatch(sw.Conditions) {
				pausedByFailures, nextRev = true, nextRev+1
				if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET state = 'paused', state_reason = 'consecutive_failures', revision = ?, updated_at = ? WHERE watch_id = ?`, nextRev, nowStr, sw.WatchID); err != nil {
					return err
				}
				if err := cancelOutstandingTx(ctx, e, tx, sw, nowStr); err != nil {
					return err
				}
			}
		case RunCanceled:
			if _, err := tx.ExecContext(ctx, `UPDATE standing_watch_settings SET last_outcome = 'canceled' WHERE watch_id = ?`, run.WatchID); err != nil {
				return err
			}
		case RunPending, RunQueued, RunRunning, RunWaitingForOwner,
			RunSkippedOverlap, RunSkippedUnchanged, RunSkippedDailyCap, RunSkippedBusy, RunMissed:
		}
		completedOneShot, err = finishExhaustedTx(ctx, tx, sw, now)
		if err != nil {
			return err
		}
		if completedOneShot {
			nextRev++
		}
		if pausedByFailures || completedOneShot {
			if err := publishWatchEventTx(ctx, e, tx, "watch.updated", run.ProjectID, "", run.WatchID, "", nextRev); err != nil {
				return err
			}
		}
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", run.ProjectID, sessionID, run.WatchID, runID, nextRev); err != nil {
		return err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	e.notifyRunCapacity(run.ProjectID)
	if pausedByFailures {
		retireWatchRuntime(e.store, sw.WatchID)
		emitStandingNotice(ctx, e, sw.ProjectID, sw.WatchID, sw.Name, NoticeStandingWatchPaused, "consecutive_failures", false)
	} else if completedOneShot {
		retireWatchRuntime(e.store, sw.WatchID)
	}
	return dispatchStandingOrRetry(ctx, e, run.ProjectID)
}

func (e *StandingEngine) NotifySessionClosedOrDeleted(ctx context.Context, sessionID string) error {
	if e == nil || !e.store.Configured() || strings.TrimSpace(sessionID) == "" {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if err := e.SettleRun(ctx, sessionID, RunCanceled); err != nil {
		return err
	}
	rows, err := e.store.db.QueryContext(ctx,
		`SELECT wr.watch_id, wr.project_id, sws.name, wr.revision
		 FROM watch_registrations wr JOIN standing_watch_settings sws ON sws.watch_id = wr.watch_id
		 WHERE wr.owner_kind = 'person' AND wr.state IN ('enabled', 'paused')
		   AND json_extract(sws.target_json, '$.kind') = 'existing_chat'
		   AND json_extract(sws.target_json, '$.session_id') = ?`, sessionID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type targetRow struct {
		watchID, projectID, name string
		rev                      int
	}
	var targets []targetRow
	for rows.Next() {
		var r targetRow
		if err := rows.Scan(&r.watchID, &r.projectID, &r.name, &r.rev); err != nil {
			return err
		}
		targets = append(targets, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	var failures []error
	for _, t := range targets {
		sw, err := e.Get(ctx, t.projectID, t.watchID)
		if err == nil && sw.Revision == t.rev {
			err = suspendStanding(ctx, e, sw, AuthorityReasonTargetUnavailable)
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func suspendStanding(ctx context.Context, e *StandingEngine, sw StandingWatch, reason AuthorityReason) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return suspendStandingTx(ctx, e, tx, sw, reason)
}

func pruneCompletedStandingWatches(ctx context.Context, s *Store, now time.Time) error {
	cutoff := now.Add(-CompletedRetentionWindow).UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `UPDATE watch_runs SET prompt_snapshot='',gate_snapshot_json=NULL,execution_json=NULL WHERE ended_at IS NOT NULL AND rtrim(ended_at,'Z')<=rtrim(?,'Z') AND (prompt_snapshot!='' OR gate_snapshot_json IS NOT NULL OR execution_json IS NOT NULL)`, cutoff); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx,
		`DELETE FROM watch_registrations WHERE owner_kind = 'person' AND state = 'completed' AND ended_at IS NOT NULL AND rtrim(ended_at,'Z')<=rtrim(?,'Z') RETURNING project_id, watch_id, revision`, cutoff)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	type retirement struct {
		project, watch string
		revision       int
	}
	var deleted []retirement
	for rows.Next() {
		var r retirement
		if err := rows.Scan(&r.project, &r.watch, &r.revision); err != nil {
			return err
		}
		deleted = append(deleted, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range deleted {
		if err := publishWatchEventTx(ctx, s.standing, tx, "watch.updated", r.project, "", r.watch, "", r.revision+1); err != nil {
			return err
		}
	}
	if len(deleted) == 0 {
		return tx.Commit()
	}
	return commitStandingTx(s.standing, tx)
}

func getWatchRunByID(ctx context.Context, s *Store, runID string) (WatchRun, error) {
	return scanWatchRun(s.db.QueryRowContext(ctx, executionSelect+" WHERE run_id=?", strings.TrimSpace(runID)))
}

func scanWatchRun(row scanner) (WatchRun, error) {
	var r WatchRun
	var status, schedStr, detailStr, createdStr, startedStr, endedStr, reserved string
	var allowInt int
	if err := row.Scan(
		&r.RunID, &r.WatchID, &r.ProjectID, &r.RunKey, &status, &schedStr, &r.SessionID,
		&r.MissedCount, &detailStr, &r.GateSnapshot, &r.PromptSnapshot,
		&r.SpendLimitUSD, &allowInt, &createdStr, &startedStr, &endedStr, &r.Sequence, &r.WatchName, &r.WatchState, &reserved,
	); err != nil {
		return WatchRun{}, err
	}
	r.Status, r.AllowUnpriced, r.ConditionDetail = WatchRunStatus(status), allowInt == 1, json.RawMessage(detailStr)
	var err error
	if r.ScheduledFor, err = time.Parse(time.RFC3339Nano, schedStr); err != nil {
		return WatchRun{}, err
	}
	if r.CreatedAt, err = time.Parse(time.RFC3339Nano, createdStr); err != nil {
		return WatchRun{}, err
	}
	for _, field := range []struct {
		raw  string
		dest **time.Time
	}{{startedStr, &r.StartedAt}, {endedStr, &r.EndedAt}, {reserved, &r.ReservedAt}} {
		if field.raw == "" {
			continue
		}
		value, err := time.Parse(time.RFC3339Nano, field.raw)
		if err != nil {
			return WatchRun{}, err
		}
		*field.dest = &value
	}
	return r, nil
}

func activeRunForWatchTx(ctx context.Context, tx *sql.Tx, watchID string) (string, bool, error) {
	var runID string
	err := tx.QueryRowContext(ctx,
		`SELECT run_id FROM watch_runs WHERE watch_id = ? AND status IN ('pending','queued', 'running', 'waiting_for_owner') ORDER BY created_at DESC,run_id LIMIT 1`,
		watchID).Scan(&runID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return runID, err == nil, err
}

// foldStandingName is the one definition of standing_watch_settings.name_folded,
// the key of its (project_id, name_folded) unique index. Every write and the
// uniqueness read derive the column from it.
func foldStandingName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func checkUniqueStandingNameTx(ctx context.Context, tx *sql.Tx, projectID, name, excludeWatchID string) error {
	var existingID string
	err := tx.QueryRowContext(ctx,
		`SELECT watch_id FROM standing_watch_settings WHERE project_id = ? AND name_folded = ? AND watch_id != ? LIMIT 1`,
		projectID, foldStandingName(name), excludeWatchID).Scan(&existingID)
	if err == nil && existingID != "" {
		return &NameTakenError{Name: name}
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

func cancelPendingAndQueuedRunsTx(ctx context.Context, tx *sql.Tx, watchID, nowStr string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT run_id FROM watch_runs WHERE watch_id = ? AND status IN ('pending', 'queued')`, watchID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	if len(ids) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE watch_runs SET status = 'canceled', reserved_at=NULL,ended_at = ? WHERE watch_id = ? AND status IN ('pending', 'queued')`, nowStr, watchID); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func sameOptionalCondition(a, b *awaitstore.Condition) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return canonicalStandingConditionKey(*a) == canonicalStandingConditionKey(*b)
}

func hasStandingTimer(conds []awaitstore.Condition) bool {
	for _, c := range conds {
		if c.Kind == "timer" {
			return true
		}
	}
	return false
}

func isAtOnlyStandingWatch(conds []awaitstore.Condition) bool {
	if len(conds) == 0 {
		return false
	}
	for _, c := range conds {
		if c.Kind != "timer" || strings.TrimSpace(c.At) == "" {
			return false
		}
	}
	return true
}

func hasStandingSourceCondition(conds []awaitstore.Condition) bool {
	for _, c := range conds {
		if conditionNeedsRootGrant(c.Kind) {
			return true
		}
	}
	return false
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func checkModelPriced(ctx context.Context, e *StandingEngine, projectID, modelID string) (bool, error) {
	if fn := e.callbacks().ModelPriceCheck; fn != nil {
		return fn(ctx, projectID, modelID)
	}
	return true, nil
}

func checkSessionTarget(ctx context.Context, e *StandingEngine, projectID, sessionID string) (bool, bool, error) {
	if fn := e.callbacks().SessionTargetCheck; fn != nil {
		return fn(ctx, projectID, sessionID)
	}
	var pid, status string
	err := e.store.db.QueryRowContext(ctx, `SELECT project_id, status FROM sessions WHERE id = ?`, strings.TrimSpace(sessionID)).Scan(&pid, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil || pid != strings.TrimSpace(projectID) {
		return false, false, err
	}
	return true, status == "busy" || status == "preparing", nil
}

func lookupProjectDefaults(ctx context.Context, e *StandingEngine, roots []string) (string, string, string) {
	if fn := e.callbacks().ProjectDefaults; fn != nil {
		return fn(ctx, roots)
	}
	return "", "", "UTC"
}

func emitStandingNotice(ctx context.Context, e *StandingEngine, projectID, watchID, watchName, code, reason string, clear bool) {
	if fn := e.callbacks().NoticeEmitter; fn != nil {
		fn(ctx, projectID, watchID, watchName, code, reason, clear)
	}
}

func publishWatchEventTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, topic, projectID, sessionID, watchID, runID string, revision int) error {
	seq, err := advanceWatchSequence(ctx, tx, projectID, runID)
	if err != nil {
		return err
	}
	if fn := e.callbacks().EventPublisher; fn != nil {
		return fn(ctx, tx, topic, projectID, sessionID, watchID, runID, revision, seq)
	}
	return nil
}

func commitStandingTx(e *StandingEngine, tx *sql.Tx) error {
	err := tx.Commit()
	if err == nil && e != nil {
		NotifyEvents(e.store)
	}
	return err
}
