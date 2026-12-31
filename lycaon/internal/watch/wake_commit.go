package watch

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func sessionWaitArmedTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var armed bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM wait_leases WHERE session_id=? AND COALESCE(worker_job_id,'')='' AND status='armed')`, sessionID).Scan(&armed)
	return armed, err
}

// queryFiresOwedTx reports whether the fires that batch wakes for are still
// untold.
func queryFiresOwedTx(ctx context.Context, tx *sql.Tx, sessionID string, batch CollectedBatch) (owed bool, err error) {
	if !batch.QueryFires {
		return false, nil
	}
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM watch_fires_owed_turn WHERE session_id=?)`, sessionID).Scan(&owed)
	return owed, err
}

// commitAmbientWakeTx runs inside the prompt insertion. The caller publishes
// diagnostics only when the prompt and the delivery have both committed.
func commitAmbientWakeTx(ctx context.Context, s *Store, tx *sql.Tx, sessionID string, batch CollectedBatch) (func(), error) {
	deliveryID := batch.DeliveryID
	var fence int64
	var stopped sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT ss.stop_fence_seq,ss.stopped_at
 FROM watch_session_state ss JOIN watch_deliveries d ON ss.queued_wake_batch_id=d.delivery_id AND d.session_id=ss.session_id
 WHERE ss.session_id=? AND d.delivery_id=? AND d.destination_kind='ambient_wake' AND d.state='reserved'`, sessionID, deliveryID).Scan(&fence, &stopped)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errWakeWithdrawn
	}
	if err != nil {
		return nil, err
	}
	stopping, err := isTreeStopping(ctx, s, sessionID)
	if err != nil {
		return nil, err
	}
	if stopped.String != "" || stopping {
		return nil, errWakeWithdrawn
	}
	armed, err := sessionWaitArmedTx(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	if armed {
		return nil, errWakeWithdrawn
	}
	hidden, err := filterDeliveryTx(ctx, s, tx, SessionOwner(sessionID), batch.Matches, nil)
	if err != nil {
		return nil, err
	}
	if hidden {
		return nil, errWakeWithdrawn
	}
	now := s.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)
	allowed, _, err := reserveHourlyWakeTx(ctx, tx, sessionID, now)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, errWakeWithdrawn
	}
	if err := acknowledgeOverflowTx(ctx, tx, batch.Overflow); err != nil {
		return nil, err
	}
	result, err := tx.ExecContext(ctx, `UPDATE watch_matches SET reservation_state='delivered' WHERE delivery_id=? AND reservation_state='reserved'`, deliveryID)
	if err != nil {
		return nil, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, err
	}
	if count != int64(len(batch.Matches)) {
		return nil, errWakeWithdrawn
	}
	demand, err := queryFiresOwedTx(ctx, tx, sessionID, batch)
	if err != nil {
		return nil, err
	}
	owners := map[string]regOwnerFact{}
	for _, m := range batch.Matches {
		if err := admitPresentation(ctx, tx, SessionOwner(sessionID), m.OccurrenceID, deliveryID); err != nil {
			return nil, err
		}
		if _, ok := owners[m.WatchID]; ok {
			continue
		}
		reg, err := loadRegistrationByIDTx(ctx, tx, m.WatchID)
		if err != nil {
			return nil, err
		}
		demand = demand || reg.Lifecycle.Delivery == DeliveryWake
		owners[m.WatchID] = regOwnerFact{watchID: m.WatchID, handle: reg.Handle, sessionID: reg.Owner.SessionID}
		if err := releaseTerminalSlotTx(ctx, tx, &reg, nowStr); err != nil {
			return nil, err
		}
	}
	if !demand {
		return nil, errWakeWithdrawn
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_deliveries SET state='committed',committed_at=? WHERE delivery_id=?`, nowStr, deliveryID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_session_state SET queued_wake_batch_id=NULL,wake_retry_due_at=NULL WHERE session_id=?`, sessionID); err != nil {
		return nil, err
	}
	if !s.diagnostics.Enabled() {
		return nil, nil
	}
	return func() {
		historicalFence := parseHistoricalStopFence(sessionID, fence, stopped, diagClockDomain(s.clock))
		observeCommittedDeliveryBoundary(s, s.diagnostics, sessionID, "", deliveryID, "ambient_wake", true, owners, historicalFence, batch, now.UTC())
	}, nil
}
