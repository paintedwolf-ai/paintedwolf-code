package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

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

	fullBasis, _ := CanonicalBasis(nil)
	for _, sessionID := range sessions {
		if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, fullBasis); err != nil {
			return err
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

	fullBasis, _ := CanonicalBasis(nil)
	for _, sessionID := range sessions {
		if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, fullBasis); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_event_watermarks (task_id, task_kind, session_id, ledger_epoch, started_global_seq, settled_global_seq)
			VALUES (?, ?, ?, ?, 0, ?)
			ON CONFLICT(task_id, session_id, ledger_epoch) DO UPDATE
			SET settled_global_seq = COALESCE(task_event_watermarks.settled_global_seq, excluded.settled_global_seq)`,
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

// ReadTaskWatermarkTx reads the durable (started_seq, settled_seq) bounds for
// (taskID, sessionID, ledgerEpoch, basisKey). If the visibility basis is
// materialized, it reads directly from task_visible_watermarks (surviving
// retention pruning); otherwise it projects task_event_watermarks onto the
// reader's basis in read-only mode.
func ReadTaskWatermarkTx(ctx context.Context, tx *sql.Tx, taskID, sessionID, ledgerEpoch, basisKey string) (int64, *int64, error) {
	if tx == nil || ledgerEpoch == "" || basisKey == "" {
		return 0, nil, nil
	}
	taskID = strings.TrimSpace(taskID)
	sessionID = strings.TrimSpace(sessionID)

	visEpoch, ok, err := LookupVisibilityBasisTx(ctx, tx, sessionID, ledgerEpoch, basisKey)
	if err != nil {
		return 0, nil, err
	}
	if ok {
		var started int64
		var settled sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT started_seq, settled_seq
			FROM task_visible_watermarks
			WHERE task_id = ? AND session_id = ? AND visible_epoch = ?`,
			taskID, sessionID, visEpoch,
		).Scan(&started, &settled)
		if err == nil {
			if !settled.Valid {
				return started, nil, nil
			}
			v := settled.Int64
			return started, &v, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, nil, err
		}
	}

	// Fallback for a read-only transaction reading a basis not yet materialized:
	// project task_event_watermarks against retained events in basisKey.
	var startedGSeq int64
	var settledGSeq sql.NullInt64
	err = tx.QueryRowContext(ctx, `
		SELECT started_global_seq, settled_global_seq
		FROM task_event_watermarks
		WHERE task_id = ? AND session_id = ? AND ledger_epoch = ?`,
		taskID, sessionID, ledgerEpoch,
	).Scan(&startedGSeq, &settledGSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, err
	}

	startedSeq, err := countBasisEventsUpToTx(ctx, tx, sessionID, ledgerEpoch, basisKey, startedGSeq)
	if err != nil {
		return 0, nil, err
	}
	if !settledGSeq.Valid {
		return startedSeq, nil, nil
	}
	settledSeq, err := countBasisEventsUpToTx(ctx, tx, sessionID, ledgerEpoch, basisKey, settledGSeq.Int64)
	if err != nil {
		return 0, nil, err
	}
	return startedSeq, &settledSeq, nil
}

func backfillTaskVisibleWatermarksTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch, visEpoch string) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, started_global_seq, settled_global_seq
		FROM task_event_watermarks
		WHERE session_id = ? AND ledger_epoch = ?`,
		sessionID, ledgerEpoch,
	)
	if err != nil {
		return err
	}
	type wm struct {
		taskID  string
		started int64
		settled sql.NullInt64
	}
	var list []wm
	for rows.Next() {
		var w wm
		if err := rows.Scan(&w.taskID, &w.started, &w.settled); err != nil {
			_ = rows.Close()
			return err
		}
		list = append(list, w)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, w := range list {
		var sSeq int64
		_ = tx.QueryRowContext(ctx, `
			SELECT COALESCE(MAX(seq), 0) FROM event_log_visible_seq
			WHERE visible_epoch = ? AND global_seq <= ?`,
			visEpoch, w.started,
		).Scan(&sSeq)
		var fSeq sql.NullInt64
		if w.settled.Valid {
			var v int64
			_ = tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0) FROM event_log_visible_seq
				WHERE visible_epoch = ? AND global_seq <= ?`,
				visEpoch, w.settled.Int64,
			).Scan(&v)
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

func countBasisEventsUpToTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch, basisKey string, maxGlobalSeq int64) (int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.kind
		FROM event_log_audience a
		JOIN event_log e ON e.global_seq = a.global_seq
		WHERE a.session_id = ? AND e.epoch = ? AND e.global_seq <= ?`,
		sessionID, ledgerEpoch, maxGlobalSeq,
	)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var count int64
	for rows.Next() {
		var kind string
		if err := rows.Scan(&kind); err != nil {
			return 0, err
		}
		if spec, ok := LookupEventKind(kind); ok && basisContainsPermission(basisKey, spec.PermissionKind) {
			count++
		}
	}
	return count, rows.Err()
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
