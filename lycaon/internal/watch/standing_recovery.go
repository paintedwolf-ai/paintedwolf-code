package watch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
)

// Session events only prompt a read. They cannot identify a run's outcome.
func (e *StandingEngine) ReconcileSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	if err := e.reconcileExecutions(ctx, sessionID); err != nil {
		e.store.heap.Upsert(KindStandingSession, sessionID, e.store.clock.Now().Add(time.Second))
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
	rows, err := e.store.db.QueryContext(ctx, reconcileStandingExecutionsSQL, startup, sessionID, startup)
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
	var left bootrecovery.Items
	for _, r := range runs {
		settleErr := r.reconcile(ctx, e, startup)
		if startup && errors.Is(settleErr, ErrStandingBusy) {
			e.store.heap.Upsert(KindStandingSession, r.session, e.store.clock.Now().Add(time.Second))
			settleErr = nil
		}
		if err := left.Settled(ctx, bootrecovery.ItemChat, r.session, settleErr); err != nil {
			return err
		}
	}
	return left.Err()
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
		e.store.heap.Upsert(KindStandingOutcome, string(status)+":"+id, e.store.clock.Now().Add(time.Second))
	}
	return err
}

func (e *StandingEngine) applyDispatchOutcome(ctx context.Context, id, sid string, status WatchRunStatus) error {
	switch status {
	case RunPending:
		return e.RequeueBusyRunByID(ctx, id)
	case RunQueued, RunRunning, RunWaitingForOwner, RunCompleted, RunFailed, RunFenced, RunCanceled,
		RunSkippedOverlap, RunSkippedUnchanged, RunSkippedDailyCap, RunSkippedBusy, RunMissed:
		return e.SettleRunByID(ctx, id, sid, status)
	default:
		return fmt.Errorf("unexpected watch run dispatch status %q", status)
	}
}

func (e *StandingEngine) retryDispatchOutcome(ctx context.Context, key string) error {
	status, id, _ := strings.Cut(key, ":")
	run, err := getWatchRunByID(ctx, e.store, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return e.applyDispatchOutcome(ctx, id, run.SessionID, WatchRunStatus(status))
}
