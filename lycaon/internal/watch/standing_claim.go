package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/pkg/api"
)

var ErrStandingBusy = errors.New("standing watch awaits capacity")
var ErrStandingWithdrawn = errors.New("standing watch reservation withdrawn")

func projectAtCapacityTx(ctx context.Context, tx *sql.Tx, projectID string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM watch_runs WHERE project_id=? AND (reserved_at IS NOT NULL OR status='running')`, projectID).Scan(&n)
	return n >= MaxConcurrentProjectRuns, err
}

func reserveStandingRun(ctx context.Context, e *StandingEngine, sw StandingWatch, run WatchRun) (bool, error) {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := e.store.clock.Now()
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM watch_runs WHERE run_id=? AND config_generation=? AND status IN ('pending','queued') AND reserved_at IS NULL`, run.RunID, sw.Revision).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := e.reviewedWatch(ctx, tx, sw.OwnerPersonID, sw.ProjectID, sw.WatchID, sw.Revision, runWatch); err != nil {
		return false, err
	}
	target := sw.Target.SessionID
	if sw.Target.Kind == api.StandingWatchTargetKindNewChat {
		target = run.SessionID
	}
	var occupied bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watch_runs
 WHERE (watch_id=? OR session_id=?) AND (reserved_at IS NOT NULL OR status IN ('running','waiting_for_owner')))`, sw.WatchID, target).Scan(&occupied); err != nil || occupied {
		return false, err
	}
	if target != "" {
		var raw string
		err := tx.QueryRowContext(ctx, "SELECT COALESCE((SELECT wake_admissions_json FROM watch_session_state WHERE session_id=?),'[]')", target).Scan(&raw)
		if err != nil {
			return false, err
		}
		if _, due := checkHourlyWakeBudget(raw, now); !due.IsZero() {
			e.retryProjectAt(sw.ProjectID, due)
			return false, nil
		}
	}
	if strings.HasPrefix(run.RunKey, "change:") {
		var last string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(last_started_at,'') FROM standing_watch_settings WHERE watch_id=?`, sw.WatchID).Scan(&last); err != nil {
			return false, err
		}
		if last != "" {
			start, err := time.Parse(time.RFC3339Nano, last)
			if err != nil {
				return false, err
			}
			if end := start.Add(time.Duration(sw.MinGapMinutes) * time.Minute); now.Before(end) {
				e.store.heap.Upsert(KindScheduleRun, standingGapPrefix+sw.WatchID, end)
				return false, nil
			}
		}
	}
	full, err := projectAtCapacityTx(ctx, tx, sw.ProjectID)
	if err != nil {
		return false, err
	}
	if full {
		if status == string(RunQueued) {
			return false, nil
		}
		if _, err := tx.ExecContext(ctx, "UPDATE watch_runs SET status='queued' WHERE run_id=?", run.RunID); err != nil {
			return false, err
		}
	} else {
		snapshot, err := json.Marshal(sw)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE watch_runs SET status='queued',reserved_at=?,execution_json=?,
 session_id=COALESCE(NULLIF(?,''),session_id) WHERE run_id=?`, now.UTC().Format(time.RFC3339Nano), string(snapshot), target, run.RunID); err != nil {
			return false, err
		}
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, target, sw.WatchID, run.RunID, sw.Revision); err != nil {
		return false, err
	}
	return !full, commitStandingTx(e, tx)
}

func (e *StandingEngine) retryProjectAt(projectID string, due time.Time) {
	e.store.heap.scheduleEarlier(DeadlineEntry{Key: DeadlineKey{KindScheduleRun, standingRetryPrefix + projectID}, DueAt: due})
}

// AdmitRunTx converts one exclusive reservation to a start inside the host submission transaction.
func (e *StandingEngine) AdmitRunTx(ctx context.Context, tx *sql.Tx, runID, sessionID string) error {
	var snapshot string
	err := tx.QueryRowContext(ctx, `SELECT execution_json FROM watch_runs WHERE run_id=? AND status='queued' AND reserved_at IS NOT NULL AND session_id=?`, runID, sessionID).Scan(&snapshot)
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
	if err := e.verifyRunTargetTx(ctx, tx, sw); err != nil {
		return err
	}
	stopped, err := isStoppedTx(ctx, tx, sessionID)
	if err != nil {
		return err
	}
	if stopped || isTreeStopping(e.store, sessionID) {
		return ErrSessionStopped
	}
	var targetOK bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sessions WHERE id=? AND project_id=? AND archived_at IS NULL)", sessionID, sw.ProjectID).Scan(&targetOK); err != nil {
		return err
	}
	if !targetOK {
		return ErrStandingWithdrawn
	}
	if sw.Target.Kind == api.StandingWatchTargetKindExistingChat {
		var idle bool
		if err := tx.QueryRowContext(ctx, "SELECT status='idle' FROM sessions WHERE id=?", sessionID).Scan(&idle); err != nil {
			return err
		}
		if !idle {
			return ErrStandingBusy
		}
	}
	now := e.store.clock.Now()
	if sw.Target.Kind == api.StandingWatchTargetKindExistingChat {
		if sessionID != sw.Target.SessionID {
			return ErrStandingWithdrawn
		}
		ok, retryAt, err := reserveHourlyWakeTx(ctx, tx, sessionID, now)
		if err != nil {
			return err
		}
		if !ok {
			e.retryProjectAt(sw.ProjectID, retryAt)
			return ErrStandingBusy
		}
	}
	n, err := countDispatchedRunsTodayTx(ctx, tx, sw.WatchID, sw.TimeZone, now)
	if err != nil {
		return err
	}
	if n >= sw.DailyRunCap {
		return &DailyCapReachedError{WatchID: sw.WatchID, DailyRunCap: sw.DailyRunCap}
	}
	started := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE watch_runs SET status='running',reserved_at=NULL,session_id=?,started_at=? WHERE run_id=?`, sessionID, started, runID); err != nil {
		return err
	}
	if err := assignBillingDayTx(ctx, tx, sw, runID, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE standing_watch_settings SET last_started_at=? WHERE watch_id=?`, started, sw.WatchID); err != nil {
		return err
	}
	return publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, sessionID, sw.WatchID, runID, sw.Revision)
}

// RequeueBusyRunByID only releases provisional starts. Admitted work cannot be uncharged.
func (e *StandingEngine) RequeueBusyRunByID(ctx context.Context, runID string) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var projectID, watchID, sid string
	var rev int
	err = tx.QueryRowContext(ctx, `UPDATE watch_runs SET status='pending',reserved_at=NULL,execution_json=NULL
 WHERE run_id=? AND status='queued' AND reserved_at IS NOT NULL AND started_at IS NULL
 RETURNING project_id,watch_id,COALESCE(session_id,''),config_generation`, runID).Scan(&projectID, &watchID, &sid, &rev)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", projectID, sid, watchID, runID, rev); err != nil {
		return err
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	e.notifyRunCapacity(projectID)
	return nil
}

// ValidateRunExecution repeats mutable provider and price checks under the chat dispatch lock.
func (e *StandingEngine) ValidateRunExecution(ctx context.Context, sw StandingWatch) error {
	current, err := e.Get(ctx, sw.ProjectID, sw.WatchID)
	if err != nil {
		return err
	}
	if current.Revision != sw.Revision || current.OwnerPersonID != sw.OwnerPersonID {
		return ErrStandingWithdrawn
	}
	if ok, err := authorizeStandingUse(ctx, e, current); err != nil {
		return err
	} else if !ok {
		return ErrStandingWithdrawn
	}
	_, model, _ := lookupProjectDefaults(ctx, e, current.Authority.RootPaths)
	fresh, err := resolveStandingExecution(ctx, e, current, model)
	if err != nil {
		return err
	}
	if fresh.ModelID != sw.ModelID {
		if sw.Target.Kind == api.StandingWatchTargetKindNewChat {
			return ErrStandingWithdrawn
		}
		e.retryProjectAt(sw.ProjectID, e.store.clock.Now())
		return ErrStandingBusy
	}
	return nil
}

func (e *StandingEngine) RunAdmission(runID, sessionID string, admitted func()) *sessionstore.SubmissionAdmission {
	return &sessionstore.SubmissionAdmission{
		BeforeCommit: func(ctx context.Context, tx *sql.Tx) error { return e.AdmitRunTx(ctx, tx, runID, sessionID) },
		AfterCommit:  func() error { NotifyEvents(e.store); admitted(); return nil },
	}
}

func (e *StandingEngine) TargetUnavailable(ctx context.Context, sw StandingWatch) error {
	return suspendStanding(ctx, e, sw, AuthorityReasonTargetUnavailable)
}

// Both chat linkage and submission admission must still own a usable target.
func (e *StandingEngine) verifyRunTargetTx(ctx context.Context, tx *sql.Tx, sw StandingWatch) error {
	current, err := e.reviewedWatch(ctx, tx, sw.OwnerPersonID, sw.ProjectID, sw.WatchID, sw.Revision, runWatch)
	if err != nil {
		return err
	}
	return verifyNewChatRoot(ctx, tx, current.ProjectID, current.Target)
}

// The root can disappear between eligibility and the host opening a chat.
// Recheck only an unadmitted reservation after the host transaction rolled back.
func (e *StandingEngine) suspendFailedReservationTx(ctx context.Context, tx *sql.Tx, runID string) (bool, error) {
	var projectID, watchID string
	err := tx.QueryRowContext(ctx, `SELECT r.project_id,r.watch_id FROM watch_runs r JOIN watch_registrations w ON w.watch_id=r.watch_id AND w.revision=r.config_generation
 WHERE r.run_id=? AND r.status='queued' AND r.reserved_at IS NOT NULL AND r.started_at IS NULL`, runID).Scan(&projectID, &watchID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sw, err := getStandingWatch(ctx, tx, projectID, watchID, e.store.clock.Now())
	if err != nil {
		return false, err
	}
	reason, err := standingAccessLoss(ctx, tx, sw)
	if reason == "" || err != nil {
		return false, err
	}
	return true, suspendStandingTx(ctx, e, tx, sw, reason)
}
