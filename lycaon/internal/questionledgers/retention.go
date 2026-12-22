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

// PruneSettledEventsTx deletes settled event_log_session_seq rows for sessionID
// in the current active epoch beyond the retention bound, and removes orphaned
// event_log rows no session still references.
//
// Rows from prior epochs are never counted against the current epoch's settled
// window and protected prior-epoch rows are preserved. Within the active epoch,
// the following rows are never dropped:
//   - verification events (is_verification = 1);
//   - audit-referenced events (audit_referenced = 1);
//   - events referenced by an open worker decision;
//   - task completion/result events whose worker result is not yet accounted for;
//   - events referenced by an active presentation reservation;
//   - events explicitly pinned in opts.PinnedGlobalSeqs.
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

	rows, err := tx.QueryContext(ctx, `
		SELECT s.seq, e.global_seq, e.kind, COALESCE(e.task_id, ''), COALESCE(e.requirement_id, ''),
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
		           WHERE pa.destination_session_id = s.session_id
		             AND pa.state = 'reserved'
		             AND (pa.occurrence_key = ('task:' || COALESCE(e.task_id, ''))
		                  OR pa.occurrence_key = ('event:event_log:' || s.session_id || ':' || s.epoch || ':' || CAST(s.seq AS TEXT)))
		       ) AS active_reservation
		FROM event_log_session_seq s
		JOIN event_log e ON e.global_seq = s.global_seq
		WHERE s.session_id = ? AND s.epoch = ? AND e.epoch = ?
		ORDER BY s.seq DESC`,
		sessionID, activeEpoch, activeEpoch,
	)
	if err != nil {
		return 0, fmt.Errorf("query retention candidates: %w", err)
	}

	var pruneSeqs []int64
	settledKept := 0
	for rows.Next() {
		var seq, globalSeq int64
		var kind, taskID, reqID string
		var isVerif, auditRef, openDec, unaccounted, activeRes int
		if err := rows.Scan(&seq, &globalSeq, &kind, &taskID, &reqID, &isVerif, &auditRef, &openDec, &unaccounted, &activeRes); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("scan retention candidate: %w", err)
		}
		if isVerif != 0 || auditRef != 0 || openDec != 0 || activeRes != 0 || opts.PinnedGlobalSeqs[globalSeq] {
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
		res, err := tx.ExecContext(ctx,
			`DELETE FROM event_log_session_seq WHERE session_id = ? AND epoch = ? AND global_seq = ?`,
			sessionID, activeEpoch, globalSeq,
		)
		if err != nil {
			return pruned, fmt.Errorf("delete event_log_session_seq: %w", err)
		}
		n, _ := res.RowsAffected()
		pruned += n
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM event_log
			WHERE global_seq = ?
			  AND epoch = ?
			  AND is_verification = 0
			  AND audit_referenced = 0
			  AND NOT EXISTS (SELECT 1 FROM event_log_session_seq WHERE global_seq = event_log.global_seq)`,
			globalSeq, activeEpoch,
		); err != nil {
			return pruned, fmt.Errorf("delete orphaned event_log row: %w", err)
		}
	}
	return pruned, nil
}
