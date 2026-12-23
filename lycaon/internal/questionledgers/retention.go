package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// DefaultSettledEventRetentionLimit is the per-session bound on settled
// event_log rows retained for ordinary event delivery within the active epoch.
const DefaultSettledEventRetentionLimit = 10000

// RetentionOptions configures which event_log rows are pinned by open
// obligations outside the core SQL tables (such as unrecovered wait leases or
// subscription pending matches managed by the subscription engine).
type RetentionOptions struct {
	Limit            int
	PinnedGlobalSeqs map[int64]bool
}

// PruneSettledEventsTx deletes settled event_log_audience and visible sequence
// rows for sessionID in the current active ledger epoch beyond the retention
// bound, and removes orphaned event_log rows no session still references.
//
// A reserved presentation pins its own event, and every event of the task it
// presents, whatever the session may currently see.
func PruneSettledEventsTx(ctx context.Context, tx *sql.Tx, sessionID string, opts RetentionOptions) (int64, error) {
	if tx == nil {
		return 0, errors.New("questionledgers: transaction required")
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0, errors.New("questionledgers: sessionID required")
	}
	activeEpoch, ok, err := ActiveEpochTx(ctx, tx)
	if err != nil || !ok {
		return 0, err
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultSettledEventRetentionLimit
	}

	reservedTasks, err := reservedPresentationTasksTx(ctx, tx, sessionID)
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT e.global_seq, e.kind, COALESCE(e.task_id, ''), COALESCE(e.requirement_id, ''),
		       e.is_verification, e.audit_referenced,
		       EXISTS (
		           SELECT 1 FROM worker_decision_log d
		           WHERE d.decision_id = e.requirement_id
		             AND d.transition = 'opened'
		             AND NOT EXISTS (
		                 SELECT 1 FROM worker_decision_log d2
		                 WHERE d2.decision_id = d.decision_id
		                   AND d2.transition IN ('answered', 'cleared')
		             )
		       ) AS open_decision,
		       EXISTS (
		           SELECT 1 FROM worker_results r
		           LEFT JOIN worker_result_dispositions disp ON disp.result_id = r.id
		           WHERE r.worker_job_id = e.task_id
		             AND disp.accounted_at IS NULL
		       ) AS unaccounted_result,
		       EXISTS (
		           SELECT 1 FROM presentation_arbitrations pa
		           WHERE pa.destination_session_id = a.session_id
		             AND pa.state = 'reserved'
		             AND pa.occurrence_key = ('event:event_log:' || CAST(e.global_seq AS TEXT))
		       ) AS active_reservation
		FROM event_log_audience a
		JOIN event_log e ON e.global_seq = a.global_seq
		WHERE a.session_id = ? AND e.epoch = ?
		ORDER BY e.global_seq DESC`,
		sessionID, activeEpoch,
	)
	if err != nil {
		return 0, fmt.Errorf("query retention candidates: %w", err)
	}

	var pruneSeqs []int64
	settledKept := 0
	for rows.Next() {
		var globalSeq int64
		var kind, taskID, reqID string
		var isVerif, auditRef, openDec, unaccounted, activeRes int
		if err := rows.Scan(&globalSeq, &kind, &taskID, &reqID, &isVerif, &auditRef, &openDec, &unaccounted, &activeRes); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan retention candidate: %w", err)
		}
		if isVerif != 0 || auditRef != 0 || openDec != 0 || activeRes != 0 || reservedTasks[taskID] || opts.PinnedGlobalSeqs[globalSeq] {
			continue
		}
		if unaccounted != 0 && (kind == "worker_finished" || kind == "result_published" || kind == "scan_finished") {
			continue
		}
		settledKept++
		if settledKept > limit {
			pruneSeqs = append(pruneSeqs, globalSeq)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(pruneSeqs) == 0 {
		return 0, nil
	}

	var pruned int64
	for _, globalSeq := range pruneSeqs {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM event_log_audience WHERE session_id = ? AND global_seq = ?`,
			sessionID, globalSeq,
		); err != nil {
			return pruned, fmt.Errorf("delete event_log_audience: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM event_log_visible_seq
			WHERE global_seq = ?
			  AND visible_epoch IN (
			      SELECT visible_epoch FROM event_log_visibility_epochs
			      WHERE session_id = ? AND ledger_epoch = ?
			  )`,
			globalSeq, sessionID, activeEpoch,
		); err != nil {
			return pruned, fmt.Errorf("delete event_log_visible_seq: %w", err)
		}
		pruned++
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM event_log
			WHERE global_seq = ?
			  AND epoch = ?
			  AND is_verification = 0
			  AND audit_referenced = 0
			  AND NOT EXISTS (SELECT 1 FROM event_log_audience WHERE global_seq = event_log.global_seq)`,
			globalSeq, activeEpoch,
		); err != nil {
			return pruned, fmt.Errorf("delete orphaned event_log row: %w", err)
		}
	}
	return pruned, nil
}

// CleanupOrphanedEventsTx deletes non-verification, non-audit event_log rows
// that no session still references in event_log_audience (for example after
// session deletion cascades event_log_audience).
func CleanupOrphanedEventsTx(ctx context.Context, tx *sql.Tx) (int64, error) {
	if tx == nil {
		return 0, errors.New("questionledgers: transaction required")
	}
	res, err := tx.ExecContext(ctx, `
		DELETE FROM event_log
		WHERE is_verification = 0
		  AND audit_referenced = 0
		  AND NOT EXISTS (
		      SELECT 1 FROM event_log_audience a WHERE a.global_seq = event_log.global_seq
		  )`)
	if err != nil {
		return 0, fmt.Errorf("cleanup orphaned event_log rows: %w", err)
	}
	return res.RowsAffected()
}

// reservedPresentationTasksTx returns the tasks whose completion still waits
// to be presented to the session.
func reservedPresentationTasksTx(ctx context.Context, tx *sql.Tx, sessionID string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT occurrence_key FROM presentation_arbitrations
		WHERE destination_session_id = ? AND state = 'reserved'`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("query reserved presentations: %w", err)
	}
	defer func() { _ = rows.Close() }()
	tasks := map[string]bool{}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan reserved presentation: %w", err)
		}
		if kind, id, _, ok := ParseTaskOccurrenceKey(key); ok {
			tasks[kind.TaskID(id)] = true
		}
	}
	return tasks, rows.Err()
}
