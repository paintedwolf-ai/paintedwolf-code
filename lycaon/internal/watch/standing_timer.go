package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	standingTimerPageSize   = 128
	standingMissedCursorKey = "standing:missed"
)

type timerPage struct {
	due          []time.Time
	next         time.Time
	priorMissed  int
	eligible     bool
	gateSnapshot string
	unchanged    bool
}

// A single lookahead distinguishes the newest due instant from a page boundary.
func nextTimerPage(sw StandingWatch, reg Registration, now time.Time) (timerPage, error) {
	var page timerPage
	after := sw.IntervalAnchor
	if raw := reg.Cursors[standingLastEvalCursorKey]; raw != "" {
		parsed, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return page, err
		}
		after = parsed
	}
	if raw := reg.Cursors[standingMissedCursorKey]; raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return page, err
		}
		page.priorMissed = n
	}
	times, err := PreviewStandingSchedule(sw.Conditions, sw.TimeZone, sw.IntervalAnchor, after, standingTimerPageSize+1)
	if err != nil {
		return page, err
	}
	for i, t := range times {
		if t.After(now) || i == standingTimerPageSize {
			page.next = t
			break
		}
		page.due = append(page.due, t)
	}
	if len(page.due) > 0 && (page.next.IsZero() || page.next.After(now)) {
		latest := page.due[len(page.due)-1]
		period := standingTriggerPeriod(sw.Conditions, sw.TimeZone, sw.IntervalAnchor, latest)
		page.eligible = now.Sub(latest) <= min(period, MaxCatchupWindow)
	}
	return page, nil
}

func fireStandingTimer(ctx context.Context, e *StandingEngine, watchID string, now time.Time) error {
	reg, err := scanRegistration(e.store.db.QueryRowContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations WHERE watch_id=?`, watchID))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && reg.Lifecycle.State != StateEnabled) {
		return nil
	}
	if err != nil {
		return err
	}
	sw, err := e.Get(ctx, reg.Owner.ProjectID, watchID)
	if err != nil {
		return err
	}
	if sw.State != StateEnabled || sw.Revision != reg.Lifecycle.Revision {
		return &RevisionConflictError{WatchID: watchID, CurrentRevision: sw.Revision}
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return err
	}
	page, err := nextTimerPage(sw, reg, now)
	if err != nil {
		return err
	}
	if page.eligible && sw.Gate != nil {
		changed, snapshot, err := evaluateStandingGate(ctx, e, sw)
		var invalid *ValidationError
		if errors.Is(err, errLedgerCoverage) || errors.As(err, &invalid) {
			return suspendStanding(ctx, e, sw, "source_unavailable")
		}
		if err != nil {
			return err
		}
		if snapshot == "" {
			return nil
		}
		page.unchanged, page.gateSnapshot = !changed, snapshot
	}
	if len(page.due) > 0 {
		if err := commitTimerPage(ctx, e, sw, reg, page, now); err != nil {
			return err
		}
	}
	if !page.next.IsZero() {
		due := page.next
		if due.Before(now) {
			due = now
		}
		e.store.heap.scheduleIfAbsent(DeadlineEntry{Key: DeadlineKey{KindStandingTimer, watchID}, DueAt: due})
	}
	if page.eligible {
		return dispatchStandingOrRetry(ctx, e, sw.ProjectID)
	}
	return nil
}

func commitTimerPage(ctx context.Context, e *StandingEngine, sw StandingWatch, reg Registration, page timerPage, now time.Time) error {
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := e.reviewedWatch(ctx, tx, sw.OwnerPersonID, sw.ProjectID, sw.WatchID, sw.Revision, scheduleWatch); err != nil {
		return err
	}
	current, err := loadRegistrationByIDTx(ctx, tx, sw.WatchID)
	if err != nil {
		return err
	}
	if current.Lifecycle.State != StateEnabled || current.Lifecycle.Revision != sw.Revision || current.Cursors[standingLastEvalCursorKey] != reg.Cursors[standingLastEvalCursorKey] {
		return &RevisionConflictError{WatchID: sw.WatchID, CurrentRevision: current.Lifecycle.Revision}
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	missed := 0
	if !page.next.IsZero() && !page.next.After(now) {
		missed = page.priorMissed + len(page.due)
	}
	latest := page.due[len(page.due)-1]
	if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET cursors_json=json_set(cursors_json, ?, ?, ?, ?),updated_at=? WHERE watch_id=?`,
		"$."+standingLastEvalCursorKey, latest.UTC().Format(time.RFC3339Nano), "$."+standingMissedCursorKey, strconv.Itoa(missed), nowStr, sw.WatchID); err != nil {
		return err
	}
	if page.unchanged {
		if _, err := tx.ExecContext(ctx, `UPDATE standing_watch_settings SET gate_baseline_json=? WHERE watch_id=?`, page.gateSnapshot, sw.WatchID); err != nil {
			return err
		}
	}
	status := RunMissed
	for i, t := range page.due {
		count, snap := 0, ""
		if page.eligible && t.Equal(latest) {
			status, err = standingTimerStatusTx(ctx, e, tx, sw, page.unchanged, now)
			if err != nil {
				return err
			}
			count, snap = page.priorMissed+i, page.gateSnapshot
		}
		if err := insertTimerRunTx(ctx, e, tx, sw, t, status, count, snap, now); err != nil {
			return err
		}
	}
	completed := false
	if page.next.IsZero() {
		completed, err = finishExhaustedTx(ctx, tx, sw, now)
		if err != nil {
			return err
		}
	}
	if completed {
		if err := publishWatchEventTx(ctx, e, tx, "watch.updated", sw.ProjectID, "", sw.WatchID, "", sw.Revision+1); err != nil {
			return err
		}
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	if completed {
		retireWatchRuntime(e.store, sw.WatchID)
	}
	return nil
}

func standingTimerStatusTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, unchanged bool, now time.Time) (WatchRunStatus, error) {
	if sw.Target.Kind == api.StandingWatchTargetKindExistingChat {
		if err := skipBusyTimersTx(ctx, e, tx, sw, now); err != nil {
			return "", err
		}
	}
	if _, active, err := activeRunForWatchTx(ctx, tx, sw.WatchID); err != nil {
		return "", err
	} else if active {
		return RunSkippedOverlap, nil
	}
	if unchanged {
		return RunSkippedUnchanged, nil
	}
	n, err := countDispatchedRunsTodayTx(ctx, tx, sw.WatchID, sw.TimeZone, now)
	if err != nil {
		return "", err
	}
	if n >= sw.DailyRunCap {
		return RunSkippedDailyCap, nil
	}
	return RunPending, nil
}

func insertTimerRunTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, scheduled time.Time, status WatchRunStatus, count int, snapshot string, now time.Time) error {
	schedStr := scheduled.UTC().Format(time.RFC3339Nano)
	runID := uuid.NewString()
	runKey := fmt.Sprintf("timer:%s:%s", sw.WatchID, schedStr)
	detail := map[string]any{"kind": "timer", "scheduled_for": schedStr}
	if status != RunMissed && scheduled.Before(now) {
		detail["catch_up"] = true
		detail["missed_count"] = count
	}
	data, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var ended any
	if status != RunPending {
		ended = nowStr
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_runs (
 run_id,watch_id,project_id,config_generation,run_key,status,scheduled_for,missed_count,
 condition_detail_json,gate_snapshot_json,prompt_snapshot,spend_limit_usd,allow_unpriced,created_at,ended_at
 ) VALUES (?,?,?,?,?,?,?,?,?,NULLIF(?,''),?,?,?,?,?)`, runID, sw.WatchID, sw.ProjectID, sw.Revision, runKey, status, schedStr, count, string(data), snapshot, sw.Prompt, sw.RunSpendLimitUSD, boolToInt(sw.AllowUnpriced), nowStr, ended); err != nil {
		return err
	}
	return publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, "", sw.WatchID, runID, sw.Revision)
}
