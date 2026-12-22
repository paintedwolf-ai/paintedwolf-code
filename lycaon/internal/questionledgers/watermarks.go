package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// RecordTaskStartedTx captures each visible session's current events.seq
// high-water mark at actual task start inside the owning transaction. Bounds
// are recorded per permission scope so withheld grants never leak watermarks
// and retention pruning never alters started_seq.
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
	for _, sessionID := range sessions {
		for _, permScope := range AllPermScopes {
			hw, _, err := SessionHighWaterSeqForScopeTx(ctx, tx, sessionID, permScope)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_event_watermarks (task_id, task_kind, session_id, epoch, perm_scope, started_seq, settled_seq)
				VALUES (?, ?, ?, ?, ?, ?, NULL)
				ON CONFLICT(task_id, session_id, epoch, perm_scope) DO NOTHING`,
				taskID, taskKind, sessionID, epoch, permScope, hw,
			); err != nil {
				return fmt.Errorf("record task start watermark: %w", err)
			}
		}
	}
	return nil
}

// RecordTaskSettledTx captures each visible session's current events.seq
// high-water mark at actual task settlement inside the owning transaction
// (called after the terminal event is appended in the same transaction).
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
	for _, sessionID := range sessions {
		for _, permScope := range AllPermScopes {
			hw, _, err := SessionHighWaterSeqForScopeTx(ctx, tx, sessionID, permScope)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_event_watermarks (task_id, task_kind, session_id, epoch, perm_scope, started_seq, settled_seq)
				VALUES (?, ?, ?, ?, ?, 0, ?)
				ON CONFLICT(task_id, session_id, epoch, perm_scope) DO UPDATE
				SET settled_seq = excluded.settled_seq`,
				taskID, taskKind, sessionID, epoch, permScope, hw,
			); err != nil {
				return fmt.Errorf("record task settled watermark: %w", err)
			}
		}
	}
	return nil
}

// ReadTaskWatermarkTx reads the durable (started_seq, settled_seq) watermarks
// captured for (taskID, sessionID, activeEpoch, permScope). Returns (0, nil)
// if no watermark exists in activeEpoch (preventing cross-epoch bounds).
func ReadTaskWatermarkTx(ctx context.Context, tx *sql.Tx, taskID, sessionID, activeEpoch, permScope string) (int64, *int64, error) {
	if tx == nil || activeEpoch == "" || permScope == "" {
		return 0, nil, nil
	}
	var started int64
	var settled sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT started_seq, settled_seq
		FROM task_event_watermarks
		WHERE task_id = ? AND session_id = ? AND epoch = ? AND perm_scope = ?`,
		strings.TrimSpace(taskID), strings.TrimSpace(sessionID), activeEpoch, permScope,
	).Scan(&started, &settled)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("read task watermark: %w", err)
	}
	if !settled.Valid {
		return started, nil, nil
	}
	v := settled.Int64
	return started, &v, nil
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
