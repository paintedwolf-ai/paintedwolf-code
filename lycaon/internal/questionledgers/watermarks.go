package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// SessionScanIDs selects the ids of the scans that a session asked for. It takes
// the session's id twice. A scan that another one replaced is no longer bound to
// the session, but keeps the bounds recorded for it.
const SessionScanIDs = `
	SELECT scan_id FROM session_scan_bindings WHERE session_id = ?
	UNION
	SELECT task_id FROM task_event_watermarks WHERE session_id = ? AND task_kind = 'scan'`

// RecordTaskStartedTx captures each visible session's current high-water mark
// at actual task start inside the owning transaction. It is idempotent per
// (task_id, session_id, ledger_epoch) so calling it again on late child
// binding records the child's start watermark without overwriting the parent's.
func RecordTaskStartedTx(ctx context.Context, tx *sql.Tx, taskKind, taskID string) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	taskKind = strings.TrimSpace(taskKind)
	taskID = strings.TrimSpace(taskID)
	sessions, err := resolveTaskAudienceTx(ctx, tx, taskKind, taskID)
	if err != nil {
		return err
	}
	return RecordSessionsTaskStartedTx(ctx, tx, taskKind, taskID, sessions...)
}

// RecordSessionsTaskStartedTx is RecordTaskStartedTx for a task whose sessions
// the caller knows.
func RecordSessionsTaskStartedTx(ctx context.Context, tx *sql.Tx, taskKind, taskID string, sessions ...string) error {
	if len(sessions) == 0 {
		return nil
	}
	epoch, err := CurrentEpochTx(ctx, tx)
	if err != nil {
		return err
	}
	maxGlobalSeq, err := maxGlobalSeqInEpochTx(ctx, tx, epoch)
	if err != nil {
		return err
	}

	allBases := CatalogPermissionBases()
	for _, sessionID := range sessions {
		for _, bk := range allBases {
			if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, bk); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_event_watermarks (task_id, task_kind, session_id, ledger_epoch, started_global_seq, settled_global_seq)
			VALUES (?, ?, ?, ?, ?, NULL)
			ON CONFLICT(task_id, session_id, ledger_epoch) DO NOTHING`,
			taskID, taskKind, sessionID, epoch, maxGlobalSeq,
		); err != nil {
			return fmt.Errorf("record task start global watermark: %w", err)
		}
		bases, err := listVisibilityBasesTx(ctx, tx, sessionID, epoch)
		if err != nil {
			return err
		}
		for _, b := range bases {
			hw, err := visibleEpochHighWaterTx(ctx, tx, b.visibleEpoch)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_visible_watermarks (task_id, session_id, visible_epoch, started_seq, settled_seq)
				VALUES (?, ?, ?, ?, NULL)
				ON CONFLICT(task_id, session_id, visible_epoch) DO NOTHING`,
				taskID, sessionID, b.visibleEpoch, hw,
			); err != nil {
				return fmt.Errorf("record task start visible watermark: %w", err)
			}
		}
	}
	return nil
}

// RecordTaskSettledTx captures the final committing high-water mark ONCE per
// real settlement inside the owning transaction (called after terminal and
// result_published events have been appended). Duplicate producer callbacks
// never overwrite an already-recorded settled_seq even if unrelated events
// arrived in between.
func RecordTaskSettledTx(ctx context.Context, tx *sql.Tx, taskKind, taskID string) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	taskKind = strings.TrimSpace(taskKind)
	taskID = strings.TrimSpace(taskID)
	sessions, err := resolveTaskAudienceTx(ctx, tx, taskKind, taskID)
	if err != nil {
		return err
	}
	return RecordSessionsTaskSettledTx(ctx, tx, taskKind, taskID, sessions...)
}

// RecordSessionsTaskSettledTx is RecordTaskSettledTx for a task whose sessions
// the caller knows.
func RecordSessionsTaskSettledTx(ctx context.Context, tx *sql.Tx, taskKind, taskID string, sessions ...string) error {
	if len(sessions) == 0 {
		return nil
	}
	epoch, err := CurrentEpochTx(ctx, tx)
	if err != nil {
		return err
	}
	maxGlobalSeq, err := maxGlobalSeqInEpochTx(ctx, tx, epoch)
	if err != nil {
		return err
	}

	allBases := CatalogPermissionBases()
	for _, sessionID := range sessions {
		for _, bk := range allBases {
			if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, bk); err != nil {
				return err
			}
		}
		// The newest events can go with another session, so the highest one left
		// may be older than the task's start.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_event_watermarks (task_id, task_kind, session_id, ledger_epoch, started_global_seq, settled_global_seq)
			VALUES (?, ?, ?, ?, 0, ?)
			ON CONFLICT(task_id, session_id, ledger_epoch) DO UPDATE
			SET settled_global_seq = COALESCE(task_event_watermarks.settled_global_seq,
			    MAX(task_event_watermarks.started_global_seq, excluded.settled_global_seq))`,
			taskID, taskKind, sessionID, epoch, maxGlobalSeq,
		); err != nil {
			return fmt.Errorf("record task settled global watermark: %w", err)
		}
		bases, err := listVisibilityBasesTx(ctx, tx, sessionID, epoch)
		if err != nil {
			return err
		}
		for _, b := range bases {
			hw, err := visibleEpochHighWaterTx(ctx, tx, b.visibleEpoch)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_visible_watermarks (task_id, session_id, visible_epoch, started_seq, settled_seq)
				VALUES (?, ?, ?, 0, ?)
				ON CONFLICT(task_id, session_id, visible_epoch) DO UPDATE
				SET settled_seq = COALESCE(task_visible_watermarks.settled_seq, excluded.settled_seq)`,
				taskID, sessionID, b.visibleEpoch, hw,
			); err != nil {
				return fmt.Errorf("record task settled visible watermark: %w", err)
			}
		}
	}
	return nil
}

// TaskBounds are a task's durable positions in one reader's event sequence.
type TaskBounds struct {
	Started int64
	Settled *int64 // nil until the task is done
}

// ReadTaskBoundsTx reads a task's bounds for one reader. It reports false when
// none were recorded in this ledger epoch.
func ReadTaskBoundsTx(ctx context.Context, tx *sql.Tx, taskID, sessionID, ledgerEpoch, basisKey string) (TaskBounds, bool, error) {
	if tx == nil || ledgerEpoch == "" || basisKey == "" {
		return TaskBounds{}, false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	visEpoch, ok, err := LookupVisibilityBasisTx(ctx, tx, sessionID, ledgerEpoch, basisKey)
	if err != nil || !ok {
		return TaskBounds{}, false, err
	}
	var bounds TaskBounds
	err = tx.QueryRowContext(ctx, `
		SELECT started_seq, settled_seq
		FROM task_visible_watermarks
		WHERE task_id = ? AND session_id = ? AND visible_epoch = ?`,
		strings.TrimSpace(taskID), sessionID, visEpoch,
	).Scan(&bounds.Started, &bounds.Settled)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskBounds{}, false, nil
	}
	return bounds, err == nil, err
}

func backfillTaskVisibleWatermarksTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch, visEpoch string) error {
	list, err := taskWatermarksTx(ctx, tx, sessionID, ledgerEpoch)
	if err != nil {
		return err
	}
	for _, w := range list {
		var sSeq int64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM event_log_visible_seq
			WHERE visible_epoch = ? AND global_seq <= ?`,
			visEpoch, w.started,
		).Scan(&sSeq); err != nil {
			return fmt.Errorf("backfill start watermark of %s: %w", w.taskID, err)
		}
		var fSeq sql.NullInt64
		if w.settled.Valid {
			var v int64
			if err := tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0) FROM event_log_visible_seq
				WHERE visible_epoch = ? AND global_seq <= ?`,
				visEpoch, w.settled.Int64,
			).Scan(&v); err != nil {
				return fmt.Errorf("backfill settled watermark of %s: %w", w.taskID, err)
			}
			fSeq = sql.NullInt64{Int64: v, Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_visible_watermarks (task_id, session_id, visible_epoch, started_seq, settled_seq)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(task_id, session_id, visible_epoch) DO NOTHING`,
			w.taskID, sessionID, visEpoch, sSeq, fSeq,
		); err != nil {
			return err
		}
	}
	return nil
}

type taskWatermark struct {
	taskID  string
	started int64
	settled sql.NullInt64
}

func taskWatermarksTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch string) (list []taskWatermark, err error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, started_global_seq, settled_global_seq
		FROM task_event_watermarks
		WHERE session_id = ? AND ledger_epoch = ?`,
		sessionID, ledgerEpoch,
	)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var w taskWatermark
		if err := rows.Scan(&w.taskID, &w.started, &w.settled); err != nil {
			return nil, err
		}
		list = append(list, w)
	}
	return list, rows.Err()
}

func maxGlobalSeqInEpochTx(ctx context.Context, tx *sql.Tx, ledgerEpoch string) (int64, error) {
	var maxSeq int64
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(global_seq), 0) FROM event_log WHERE epoch = ?`,
		ledgerEpoch,
	).Scan(&maxSeq)
	return maxSeq, err
}

func visibleEpochHighWaterTx(ctx context.Context, tx *sql.Tx, visibleEpoch string) (int64, error) {
	var nextSeq int64
	err := tx.QueryRowContext(ctx,
		`SELECT next_seq FROM event_log_visibility_epochs WHERE visible_epoch = ?`,
		visibleEpoch,
	).Scan(&nextSeq)
	if err != nil {
		return 0, err
	}
	if nextSeq <= 1 {
		return 0, nil
	}
	return nextSeq - 1, nil
}

func resolveTaskAudienceTx(ctx context.Context, tx *sql.Tx, taskKind, taskID string) ([]string, error) {
	switch taskKind {
	case "worker":
		return resolveWorkerJobAudienceTx(ctx, tx, taskID, true)
	case "scan":
		return resolveScanAudienceTx(ctx, tx, taskID)
	default:
		return nil, fmt.Errorf("questionledgers: unknown task kind %q", taskKind)
	}
}
