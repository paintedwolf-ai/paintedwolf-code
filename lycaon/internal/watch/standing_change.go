package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
)

// recordStanding keeps a sample's match for the next run of a standing watch.
func (sample *sourceSample) recordStanding(ctx context.Context, s *Store, match MatchInput, updates map[string]string) (bool, error) {
	e, reg := s.Standing(), sample.reg
	sw, err := e.Get(ctx, reg.Owner.ProjectID, reg.WatchID)
	if err != nil || sw.State != StateEnabled {
		return false, err
	}
	if sw.Revision != reg.Lifecycle.Revision {
		return false, &RevisionConflictError{WatchID: sw.WatchID, CurrentRevision: sw.Revision}
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	now := s.clock.Now()
	if claimed, err := sample.claimTx(ctx, tx, now); err != nil || !claimed {
		return false, err
	}
	change := coalescedStandingChange{Alternative: match.Alternative, OccurrenceID: match.OccurrenceID, SourceKind: match.SourceKind, Evidence: match.Evidence, ObservedAt: now.UTC().Format(time.RFC3339Nano)}
	return true, commitStandingChange(ctx, e, tx, sw, &change, updates, now)
}

func flushPendingStandingChange(ctx context.Context, e *StandingEngine, watchID string, now time.Time) error {
	sw, err := scanStandingWatch(e.store.db.QueryRowContext(ctx, `SELECT `+standingWatchColumns+` FROM watch_registrations wr
 JOIN standing_watch_settings sws ON sws.watch_id=wr.watch_id WHERE wr.watch_id=?`, watchID), now)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && sw.State != StateEnabled) {
		return nil
	}
	if err != nil {
		return err
	}
	if ok, err := authorizeStandingUse(ctx, e, sw); !ok || err != nil {
		return err
	}
	tx, err := e.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return commitStandingChange(ctx, e, tx, sw, nil, nil, now)
}

// A nil observation flushes the current payload under the same lock as its removal.
func commitStandingChange(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, observation *coalescedStandingChange, cursors map[string]string, now time.Time) error {
	if _, err := e.reviewedWatch(ctx, tx, sw.OwnerPersonID, sw.ProjectID, sw.WatchID, sw.Revision, scheduleWatch); err != nil {
		return err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, sw.WatchID)
	if err != nil {
		return err
	}
	if reg.Lifecycle.State != StateEnabled || reg.Lifecycle.Revision != sw.Revision {
		return &RevisionConflictError{WatchID: sw.WatchID, CurrentRevision: reg.Lifecycle.Revision}
	}
	var started string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(last_started_at,'') FROM standing_watch_settings WHERE watch_id=?`, sw.WatchID).Scan(&started); err != nil {
		return err
	}
	var gapEnd time.Time
	if started != "" {
		last, err := time.Parse(time.RFC3339Nano, started)
		if err != nil {
			return err
		}
		gapEnd = last.Add(time.Duration(sw.MinGapMinutes) * time.Minute)
	}
	if reg.Cursors == nil {
		reg.Cursors = make(map[string]string)
	}
	for k, v := range cursors {
		reg.Cursors[k] = v
	}
	var pending []coalescedStandingChange
	if raw := reg.Cursors[standingPendingChangeKey]; raw != "" {
		if err := json.Unmarshal([]byte(raw), &pending); err != nil {
			return err
		}
	}
	if observation != nil {
		// One latest payload per configured alternative, in observation order.
		pending = slices.DeleteFunc(pending, func(c coalescedStandingChange) bool { return c.Alternative == observation.Alternative })
		pending = append(pending, *observation)
	}
	if len(pending) > 0 {
		if now.Before(gapEnd) {
			raw, err := json.Marshal(pending)
			if err != nil {
				return err
			}
			reg.Cursors[standingPendingChangeKey] = string(raw)
		} else {
			for _, change := range pending {
				if err := enqueueStandingChangeTx(ctx, e, tx, sw, change, now); err != nil {
					return err
				}
			}
			delete(reg.Cursors, standingPendingChangeKey)
		}
		raw, err := json.Marshal(reg.Cursors)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET cursors_json=?, updated_at=? WHERE watch_id=?`, string(raw), now.UTC().Format(time.RFC3339Nano), sw.WatchID); err != nil {
			return err
		}
		if now.Before(gapEnd) {
			if err := publishWatchEventTx(ctx, e, tx, "watch.updated", sw.ProjectID, "", sw.WatchID, "", sw.Revision); err != nil {
				return err
			}
		}
	}
	if err := commitStandingTx(e, tx); err != nil {
		return err
	}
	if now.Before(gapEnd) {
		e.store.heap.Upsert(KindStandingGap, sw.WatchID, gapEnd)
		return nil
	}
	return dispatchStandingOrRetry(ctx, e, sw.ProjectID)
}

func enqueueStandingChangeTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, change coalescedStandingChange, now time.Time) error {
	runKey := fmt.Sprintf("change:%s:%s", sw.WatchID, change.OccurrenceID)
	detail := map[string]any{}
	maps.Copy(detail, change.Evidence)
	detail["alternative"] = change.Alternative
	detailBytes, err := json.Marshal(detail)
	if err != nil {
		return err
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	var existing int
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watch_runs WHERE run_key=?)`, runKey).Scan(&existing); err != nil || existing != 0 {
		return err
	}
	_, active, err := activeRunForWatchTx(ctx, tx, sw.WatchID)
	if err != nil {
		return err
	}
	var pendingID string
	err = tx.QueryRowContext(ctx, pendingChangeRunSQL, sw.WatchID, sw.Revision, change.Alternative).Scan(&pendingID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if pendingID != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE watch_runs SET condition_detail_json=?,scheduled_for=? WHERE run_id=?`, string(detailBytes), nowStr, pendingID); err != nil {
			return err
		}
		return publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, "", sw.WatchID, pendingID, sw.Revision)
	}
	status := RunPending
	var endedAt any
	if !active {
		dispatched, err := countDispatchedRunsTodayTx(ctx, tx, sw.WatchID, sw.TimeZone, now)
		if err != nil {
			return err
		}
		if dispatched >= sw.DailyRunCap {
			status, endedAt = RunSkippedDailyCap, nowStr
		}
	}
	runID := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_runs (
 run_id,watch_id,project_id,config_generation,run_key,status,scheduled_for,missed_count,
 condition_detail_json,prompt_snapshot,spend_limit_usd,allow_unpriced,created_at,ended_at
 ) VALUES (?,?,?,?,?,?,?,0,?,?,?,?,?,?)`, runID, sw.WatchID, sw.ProjectID, sw.Revision, runKey, status, nowStr, string(detailBytes), sw.Prompt, sw.RunSpendLimitUSD, boolToInt(sw.AllowUnpriced), nowStr, endedAt); err != nil {
		return err
	}
	return publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, "", sw.WatchID, runID, sw.Revision)
}

func skipBusyTimersTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, now time.Time) error {
	rows, err := tx.QueryContext(ctx, `UPDATE watch_runs SET status='skipped_busy',ended_at=? WHERE watch_id=? AND status='pending' AND run_key LIKE 'timer:%' RETURNING run_id`, now.UTC().Format(time.RFC3339Nano), sw.WatchID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, "", sw.WatchID, id, sw.Revision); err != nil {
			return err
		}
	}
	return nil
}
