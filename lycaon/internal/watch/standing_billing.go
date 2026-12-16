package watch

import (
	"context"
	"database/sql"
	"time"
)

// A zone edit may extend a charged day but never opens a second allowance
// before its promised reset. Both boundaries are absolute instants.
type billingDay struct{ start, reset time.Time }

func watchBillingDay(zone string, now time.Time, startNS, resetNS int64) (billingDay, error) {
	if resetNS > now.UnixNano() {
		return billingDay{time.Unix(0, startNS).UTC(), time.Unix(0, resetNS).UTC()}, nil
	}
	loc, err := loadConditionLocation(zone)
	if err != nil {
		return billingDay{}, err
	}
	y, m, d := now.In(loc).Date()
	return billingDay{time.Date(y, m, d, 0, 0, 0, 0, loc).UTC(), time.Date(y, m, d+1, 0, 0, 0, 0, loc).UTC()}, nil
}

func billingDayTx(ctx context.Context, tx *sql.Tx, id, zone string, now time.Time) (billingDay, error) {
	var start, reset int64
	err := tx.QueryRowContext(ctx, `SELECT billing_start_ns,billing_reset_ns FROM standing_watch_settings WHERE watch_id=?`, id).Scan(&start, &reset)
	if err != nil {
		return billingDay{}, err
	}
	return watchBillingDay(zone, now, start, reset)
}

func extendBillingDayTx(ctx context.Context, tx *sql.Tx, sw StandingWatch, zone string, now time.Time) error {
	if sw.TimeZone == zone {
		return nil
	}
	day, err := billingDayTx(ctx, tx, sw.WatchID, sw.TimeZone, now)
	if err != nil {
		return err
	}
	next, err := watchBillingDay(zone, day.reset.Add(-time.Nanosecond), 0, 0)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE standing_watch_settings SET billing_reset_ns=? WHERE watch_id=? AND billing_reset_ns>?`, next.reset.UnixNano(), sw.WatchID, now.UnixNano())
	return err
}

func countDispatchedRunsTodayTx(ctx context.Context, tx *sql.Tx, watchID, zone string, now time.Time) (int, error) {
	day, err := billingDayTx(ctx, tx, watchID, zone, now)
	if err != nil {
		return 0, err
	}
	var count int
	err = tx.QueryRowContext(ctx, `SELECT count(*) FROM watch_runs WHERE watch_id=? AND billing_start_ns=?`, watchID, day.start.UnixNano()).Scan(&count)
	return count, err
}

// assignBillingDayTx runs inside the durable prompt admission transaction.
func assignBillingDayTx(ctx context.Context, tx *sql.Tx, sw StandingWatch, runID string, now time.Time) error {
	day, err := billingDayTx(ctx, tx, sw.WatchID, sw.TimeZone, now)
	if err != nil {
		return err
	}
	var id string
	err = tx.QueryRowContext(ctx, `UPDATE watch_runs SET billing_start_ns=? WHERE run_id=? AND watch_id=? AND billing_start_ns IS NULL AND status='running' RETURNING run_id`, day.start.UnixNano(), runID, sw.WatchID).Scan(&id)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE standing_watch_settings SET billing_start_ns=?,billing_reset_ns=? WHERE watch_id=?`, day.start.UnixNano(), day.reset.UnixNano(), sw.WatchID)
	return err
}
