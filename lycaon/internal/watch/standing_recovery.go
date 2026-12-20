package watch

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const (
	standingSessionPrefix = "standing-session:"
	standingOutcomePrefix = "standing-outcome:"
)

// Session events only prompt a read. They cannot identify a run's outcome.
func (e *StandingEngine) ReconcileSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if err := e.reconcileExecutions(ctx, sessionID); err != nil {
		e.store.heap.Upsert(KindScheduleRun, standingSessionPrefix+sessionID, e.store.clock.Now().Add(time.Second))
		return err
	}
	return nil
}

// Recover the entire admission set before dispatch can claim any free slot.
func (e *StandingEngine) recoverExecutions(ctx context.Context) error {
	e.mu.Lock()
	e.recovering = true
	e.mu.Unlock()
	defer func() { e.mu.Lock(); e.recovering = false; e.mu.Unlock() }()
	return e.reconcileExecutions(ctx, "")
}

type durableExecution struct {
	id, session, submission, turn string
	status                        WatchRunStatus
	pending, lost, unadmitted     bool
}

func (e *StandingEngine) reconcileExecutions(ctx context.Context, sessionID string) error {
	startup := sessionID == ""
	rows, err := e.store.db.QueryContext(ctx, `SELECT r.run_id,COALESCE(r.session_id,''),r.status,COALESCE(p.status,''),CASE WHEN t.status IN ('running','recovering') AND NOT EXISTS(SELECT 1 FROM turn_attempts a WHERE a.id=t.active_attempt_id AND a.turn_id=t.id AND a.status='running') THEN '' ELSE COALESCE(t.status,'') END,
 EXISTS(SELECT 1 FROM checkpoints c WHERE c.id=r.checkpoint_id AND c.session_id=r.session_id AND c.status='pending'),
 r.created_session_id IS NOT NULL AND r.session_id IS NULL,
 r.started_at IS NULL AND r.billing_start_ns IS NULL AND NOT EXISTS(SELECT 1 FROM prompt_submissions p2 WHERE p2.id=r.run_id)
 FROM watch_runs r
 LEFT JOIN prompt_submissions p ON p.id=r.run_id AND p.session_id=r.session_id AND p.project_id=r.project_id AND p.origin='loop_wake'
 LEFT JOIN turn_submissions ts ON ts.submission_id=p.id
 LEFT JOIN turns t ON t.id=ts.turn_id AND t.session_id=r.session_id
 WHERE (? OR r.session_id=?) AND (r.status IN ('running','waiting_for_owner') OR
 (? AND (r.reserved_at IS NOT NULL OR (r.status IN ('pending','queued') AND r.created_session_id IS NOT NULL AND r.session_id IS NULL))))`, startup, sessionID, startup)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var runs []durableExecution
	for rows.Next() {
		var r durableExecution
		if err := rows.Scan(&r.id, &r.session, &r.status, &r.submission, &r.turn, &r.pending, &r.lost, &r.unadmitted); err != nil {
			return err
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !startup && len(runs) == 0 {
		var projectID string
		err := e.store.db.QueryRowContext(ctx, "SELECT project_id FROM sessions WHERE id=? AND status='idle'", sessionID).Scan(&projectID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return dispatchStandingOrRetry(ctx, e, projectID)
	}
	for _, r := range runs {
		if err := r.reconcile(ctx, e, startup); err != nil {
			if !startup || !errors.Is(err, ErrStandingBusy) {
				return err
			}
			e.store.heap.Upsert(KindScheduleRun, standingSessionPrefix+r.session, e.store.clock.Now().Add(time.Second))
		}
	}
	return nil
}

func (r durableExecution) reconcile(ctx context.Context, e *StandingEngine, startup bool) error {
	status := RunFailed
	switch {
	case r.lost || r.session == "" && r.status != RunQueued:
		status = RunCanceled
	case r.status == RunQueued && r.unadmitted:
		return e.RequeueBusyRunByID(ctx, r.id)
	case r.status == RunQueued:
		// A provisional row with a submission is ambiguous and cannot be replayed.
	case r.submission == "canceled" || r.submission == "interrupted" || r.turn == "interrupted":
		status = RunCanceled
	case r.submission == "failed" || r.turn == "failed":
	case r.submission == "complete" || r.turn == "complete":
		status = RunCompleted
	case r.pending && r.submission == "running" && r.status == RunWaitingForOwner:
		return nil
	case r.submission == "running" && (r.turn == "running" || r.turn == "recovering"):
		if r.status != RunWaitingForOwner {
			return nil
		}
		err := e.resumeRun(ctx, r.id, r.session)
		var denied *NotOwnerError
		if !errors.Is(err, ErrSessionStopped) && !errors.As(err, &denied) {
			return err
		}
		status = RunCanceled
	case !startup:
		return nil
	}
	return e.SettleRunByID(ctx, r.id, r.session, status)
}

// FinishDispatch retains the exact requested operation across transient
// transaction or outbox errors. Crash recovery uses the submission instead.
func (e *StandingEngine) FinishDispatch(ctx context.Context, id, sid string, status WatchRunStatus) error {
	err := e.applyDispatchOutcome(ctx, id, sid, status)
	if err != nil {
		e.store.heap.Upsert(KindScheduleRun, standingOutcomePrefix+string(status)+":"+id, e.store.clock.Now().Add(time.Second))
	}
	return err
}

func (e *StandingEngine) applyDispatchOutcome(ctx context.Context, id, sid string, status WatchRunStatus) error {
	switch status {
	case RunPending:
		return e.RequeueBusyRunByID(ctx, id)
	default:
		return e.SettleRunByID(ctx, id, sid, status)
	}
}

func (e *StandingEngine) retryDispatchOutcome(ctx context.Context, key string) error {
	status, id, _ := strings.Cut(key, ":")
	run, err := getWatchRunByID(ctx, e.store, id)
	if err != nil {
		return err
	}
	return e.applyDispatchOutcome(ctx, id, run.SessionID, WatchRunStatus(status))
}
