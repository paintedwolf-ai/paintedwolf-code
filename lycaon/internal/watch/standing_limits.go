package watch

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

func cancelOutstandingTx(ctx context.Context, e *StandingEngine, tx *sql.Tx, sw StandingWatch, now string) error {
	ids, err := cancelPendingAndQueuedRunsTx(ctx, tx, sw.WatchID, now)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := publishWatchEventTx(ctx, e, tx, "watch_run.updated", sw.ProjectID, "", sw.WatchID, id, sw.Revision+1); err != nil {
			return err
		}
	}
	return nil
}

// Use the durable cursor. A delayed scheduler may still owe an occurrence before now.
func finishExhaustedTx(ctx context.Context, tx *sql.Tx, sw StandingWatch, now time.Time) (bool, error) {
	if sw.State != StateEnabled || !isAtOnlyStandingWatch(sw.Conditions) {
		return false, nil
	}
	if _, active, err := activeRunForWatchTx(ctx, tx, sw.WatchID); err != nil || active {
		return false, err
	}
	reg, err := loadRegistrationByIDTx(ctx, tx, sw.WatchID)
	if err != nil {
		return false, err
	}
	last, err := time.Parse(time.RFC3339Nano, reg.Cursors[standingLastEvalCursorKey])
	if err != nil {
		return false, err
	}
	next, err := PreviewStandingSchedule(sw.Conditions, sw.TimeZone, sw.IntervalAnchor, last, 1)
	if err != nil || len(next) > 0 {
		return false, err
	}
	timestamp := now.UTC().Format(time.RFC3339Nano)
	_, err = tx.ExecContext(ctx, `UPDATE watch_registrations SET state='completed',state_reason=NULL,ended_at=?,revision=revision+1,updated_at=? WHERE watch_id=?`, timestamp, timestamp, sw.WatchID)
	return err == nil, err
}

func (e *StandingEngine) notifyRunCapacity(projectID string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if ch := e.capacityChanged[projectID]; ch != nil {
		close(ch)
		delete(e.capacityChanged, projectID)
	}
}

func (e *StandingEngine) capacitySignal(projectID string) <-chan struct{} {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.capacityChanged[projectID] == nil {
		e.capacityChanged[projectID] = make(chan struct{})
	}
	return e.capacityChanged[projectID]
}

// AwaitResume gates the continuation itself. Subscribe before checking the
// durable count so a concurrent release cannot be missed.
func (e *StandingEngine) AwaitResume(ctx context.Context, projectID, runID, sessionID string) error {
	if e == nil || !e.store.Configured() {
		return nil
	}
	for {
		changed := e.capacitySignal(projectID)
		err := e.resumeRun(ctx, runID, sessionID)
		if !errors.Is(err, ErrStandingBusy) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-changed:
		}
	}
}
