package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	awaitstore "github.com/lycaon/lycaon/internal/await"
)

func releaseReservationTx(ctx context.Context, tx *sql.Tx, sessionID, deliveryID string) error {
	var state string
	err := tx.QueryRowContext(ctx,
		`SELECT state FROM watch_deliveries WHERE delivery_id = ? AND session_id = ?`,
		deliveryID, sessionID).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "reserved") {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_matches SET reservation_state = 'pending', delivery_id = NULL WHERE delivery_id = ? AND reservation_state = 'reserved'`,
		deliveryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM watch_deliveries WHERE delivery_id = ? AND state = 'reserved'`,
		deliveryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE watch_presentation_claims SET claim_kind=?,receipt_id='' WHERE session_id=? AND receipt_id=? AND state='queued' AND claim_kind=?", string(ClaimWatchEvidence), sessionID, deliveryID, string(ClaimCollectedFrame)); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`UPDATE watch_session_state SET queued_wake_batch_id = NULL WHERE session_id = ? AND queued_wake_batch_id = ?`,
		sessionID, deliveryID)
	return err
}

// A frozen payload is indivisible. Invalidate it before draining the affected watch.
func releaseWatchReservationsTx(ctx context.Context, tx *sql.Tx, reg Registration) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT delivery_id FROM watch_matches WHERE watch_id=? AND reservation_state='reserved'`, reg.WatchID)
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
		if err := releaseReservationTx(ctx, tx, reg.Owner.SessionID, id); err != nil {
			return err
		}
	}
	return nil
}

func filterFinalReceipt(ctx context.Context, s *Store, reg Registration, r *CancelReceipt) error {
	may := matchAuthority(ctx, s, reg)
	for i, m := range r.UnclaimedMatches {
		reason, err := may(m.SourceKind).withheld()
		if err != nil {
			return err
		}
		if reason != "" {
			r.UnclaimedMatches[i] = redactRecordedMatch(m, reg.WatchID, reason)
		}
	}
	allowed, _, err := everyCondition(reg, may)
	if err != nil {
		return err
	}
	if !allowed {
		r.OmittedMatchRefs, r.Overflow = nil, nil
	}
	return nil
}

// A replay freezes match membership, never the right to view its contents.
func filterDeliveryTx(ctx context.Context, s *Store, tx *sql.Tx, owner Owner, matches []RecordedMatch, status map[string]map[string]string) (bool, error) {
	watches := map[string]func(string) authorityAnswer{}
	for i, m := range matches {
		may, seen := watches[m.WatchID]
		if !seen {
			reg, err := loadRegistrationByIDTx(ctx, tx, m.WatchID)
			if err != nil {
				return false, err
			}
			if reg.Owner.SessionID != owner.SessionID || reg.Owner.WorkerJobID != owner.WorkerJobID || reg.Owner.Kind != owner.Kind || owner.ProjectID != "" && owner.ProjectID != reg.Owner.ProjectID {
				return false, &UnknownHandleError{Handle: m.Handle}
			}
			may = matchAuthority(ctx, s, reg)
			watches[m.WatchID] = may
		}
		reason, err := may(m.SourceKind).withheld()
		if err != nil {
			return false, err
		}
		if reason != "" || m.Restricted {
			matches[i] = redactRecordedMatch(m, m.WatchID, reason)
			delete(status, m.Handle)
		}
	}
	for _, m := range matches {
		if m.Restricted {
			return true, nil
		}
	}
	return false, nil
}

// PresentWait rechecks a durable winner just before its transcript or host turn is assembled.
func (s *Store) PresentWait(ctx context.Context, sessionID, jobID string, winner awaitstore.Condition) (awaitstore.Condition, error) {
	if winner.Kind != ConditionWatchMatch {
		return winner, nil
	}
	var report watchWinnerReport
	if err := json.Unmarshal([]byte(winner.Report), &report); err != nil {
		return awaitstore.Condition{}, err
	}
	if len(report.Matches) == 0 {
		if report.Terminal == nil {
			return awaitstore.Condition{}, errors.New("watch winner has neither matches nor a terminal result")
		}
		winner.ReceiptHandles = nil
		return winner, nil
	}
	if !s.Configured() {
		return awaitstore.Condition{}, errors.New("watch store unavailable for wait delivery")
	}
	owner := SessionOwner(sessionID)
	if jobID != "" {
		owner = JobOwner(sessionID, jobID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return awaitstore.Condition{}, err
	}
	defer func() { _ = tx.Rollback() }()
	hidden, err := filterDeliveryTx(ctx, s, tx, owner, report.Matches, nil)
	if err != nil {
		return awaitstore.Condition{}, err
	}
	if hidden {
		return buildWatchWinner(report.Matches, report.Terminal, report.ActiveHandles, report.DeliveryID, nil)
	}
	winner.ReceiptHandles = matchReceiptHandles(report.Matches)
	return winner, nil
}

// A reservation may outlive further compaction. Only acknowledge the delivered snapshot.
func acknowledgeOverflowTx(ctx context.Context, tx *sql.Tx, summary *OverflowSummary) error {
	if summary == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE watch_registrations SET overflow_count=0, overflow_summary_json=NULL
 WHERE watch_id=? AND overflow_count=? AND json_extract(overflow_summary_json,'$.last_seq')=?`,
		summary.WatchID, summary.CompactedCount, summary.LastSeq)
	return err
}
