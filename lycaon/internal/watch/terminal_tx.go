package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
)

func cancelRegistrationTx(ctx context.Context, s *Store, tx *sql.Tx, reg Registration, outcome TerminalOutcome, now time.Time) (CancelReceipt, []wokeLease, error) {
	if reg.Lifecycle.FinalReceiptID != "" {
		var saved string
		err := tx.QueryRowContext(ctx,
			`SELECT COALESCE(final_receipt_json, '') FROM watch_registrations WHERE watch_id = ?`,
			reg.WatchID).Scan(&saved)
		if err == nil && saved != "" {
			var receipt CancelReceipt
			if err := json.Unmarshal([]byte(saved), &receipt); err == nil {
				return receipt, nil, nil
			}
		}
	}

	if err := releaseWatchReservationsTx(ctx, tx, reg); err != nil {
		return CancelReceipt{}, nil, err
	}
	unclaimed, err := loadPendingMatchesTx(ctx, tx, reg.WatchID)
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	priorRefs, err := listDeliveryIDsForWatchTx(ctx, tx, reg.WatchID)
	if err != nil {
		return CancelReceipt{}, nil, err
	}

	nowStr := now.UTC().Format(time.RFC3339Nano)
	receiptID := uuid.NewString()
	finalOutcome := outcome
	if reg.Lifecycle.State == StateTerminal && reg.Lifecycle.Outcome != "" {
		finalOutcome = reg.Lifecycle.Outcome
	}

	var matchIDs []string
	var bounded []RecordedMatch
	usedBytes := 0
	var omitted []string
	var omittedCount int
	for _, m := range unclaimed {
		m.Handle = reg.Handle
		matchIDs = append(matchIDs, m.MatchID)
		entryBytes := len(m.Evidence) + 64
		if len(bounded) == 0 || usedBytes+entryBytes <= MaxBatchBytes {
			bounded = append(bounded, m)
			usedBytes += entryBytes
		} else {
			omittedCount++
			if len(omitted) < MaxBufferedMatches {
				omitted = append(omitted, m.MatchID)
			}
		}
	}
	for _, id := range matchIDs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE watch_matches SET reservation_state = 'canceled', delivery_id = ? WHERE match_id = ?`,
			receiptID, id); err != nil {
			return CancelReceipt{}, nil, err
		}
	}

	receipt := CancelReceipt{
		ReceiptID:        receiptID,
		WatchID:          reg.WatchID,
		Handle:           reg.Handle,
		State:            StateTerminal,
		Outcome:          finalOutcome,
		UnclaimedMatches: bounded,
		OmittedMatches:   omittedCount, OmittedMatchRefs: omitted,
		Overflow:          reg.Lifecycle.Overflow,
		PriorDeliveryRefs: priorRefs,
	}
	receiptBytes, err := json.Marshal(receipt)
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations
		SET state = 'terminal', terminal_outcome = ?, slot_released = 1,
		    final_receipt_id = ?, final_receipt_json = ?,
		    ended_at = COALESCE(ended_at, ?), revision = revision + 1, updated_at = ?
		WHERE watch_id = ?`,
		string(finalOutcome), receiptID, string(receiptBytes), nowStr, nowStr, reg.WatchID,
	); err != nil {
		return CancelReceipt{}, nil, err
	}

	matchIDJSON, err := json.Marshal(matchIDs)
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	watchIDJSON, err := json.Marshal([]string{reg.WatchID})
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_deliveries
		(delivery_id, session_id, worker_job_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at, committed_at)
		VALUES (?, ?, NULLIF(?, ''), 'final_receipt', ?, ?, ?, ?, 'committed', ?, ?)`,
		receiptID, reg.Owner.SessionID, reg.Owner.WorkerJobID, reg.WatchID,
		string(matchIDJSON), string(watchIDJSON), string(receiptBytes), nowStr, nowStr,
	); err != nil {
		return CancelReceipt{}, nil, err
	}

	woke, err := settleSelectedLeasesForWatchTx(ctx, s, tx, reg.WatchID, now)
	if err != nil {
		return CancelReceipt{}, nil, err
	}
	return receipt, woke, nil
}

func transitionTerminalTx(ctx context.Context, tx *sql.Tx, reg Registration, outcome TerminalOutcome, now time.Time) error {
	if reg.Lifecycle.State == StateTerminal {
		return nil
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	pending, err := countPendingMatchesTx(ctx, tx, reg.WatchID)
	if err != nil {
		return err
	}
	slotReleased := 0
	if pending == 0 {
		slotReleased = 1
	}
	_, err = tx.ExecContext(ctx, `UPDATE watch_registrations
		SET state = 'terminal', terminal_outcome = ?, slot_released = CASE WHEN slot_released = 1 THEN 1 ELSE ? END,
		    ended_at = COALESCE(ended_at, ?), revision = revision + 1, updated_at = ?
		WHERE watch_id = ? AND state = 'live'`,
		string(outcome), slotReleased, nowStr, nowStr, reg.WatchID)
	return err
}

func expireWatch(ctx context.Context, s *Store, watchID string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	reg, err := loadRegistrationByIDTx(ctx, tx, watchID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if reg.Lifecycle.State != StateLive || reg.Lifecycle.ExpiresAt.After(now) {
		if reg.Lifecycle.State == StateLive {
			s.heap.Upsert(KindWatchExpiry, reg.WatchID, reg.Lifecycle.ExpiresAt)
		}
		return nil
	}
	return commitExpiry(ctx, s, tx, reg, now)
}

func expiredAgent(reg Registration, now time.Time) bool {
	return reg.Owner.Kind != OwnerPerson && reg.Lifecycle.State == StateLive && !reg.Lifecycle.ExpiresAt.After(now)
}

func commitExpiry(ctx context.Context, s *Store, tx *sql.Tx, reg Registration, now time.Time) error {
	return commitTerminalObservation(ctx, s, tx, reg, OutcomeExpired, now)
}
func commitTerminalObservation(ctx context.Context, s *Store, tx *sql.Tx, reg Registration, outcome TerminalOutcome, now time.Time) error {
	if err := transitionTerminalTx(ctx, tx, reg, outcome, now); err != nil {
		return err
	}
	if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
		return err
	}
	woke, err := settleSelectedLeasesForWatchTx(ctx, s, tx, reg.WatchID, now)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	NotifyEvents(s)
	retireWatchRuntime(s, reg.WatchID)
	for _, w := range woke {
		s.heap.Remove(KindWaitDeadline, w.lease.ID)
		notifyLeaseWake(s, ctx, w.lease, w.winner)
	}
	return nil
}

// RetireOwner retires all live watches belonging to a completed/canceled worker job or closed session,
// freeing slots and tearing down timers and sampler probes immediately.
func (s *Store) RetireOwner(ctx context.Context, owner Owner) error {
	if !s.Configured() {
		return nil
	}
	owner = owner.Normalized()
	if owner.SessionID == "" {
		return nil
	}
	now := s.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var canceledLeases []string
	if owner.Kind == OwnerJob && owner.WorkerJobID != "" {
		canceledLeases, err = cancelJobWaitLeasesTx(ctx, tx, owner.SessionID, owner.WorkerJobID, nowStr)
		if err != nil {
			return err
		}
	}
	regs, err := loadOwnerRegistrationsTx(ctx, tx, owner)
	if err != nil {
		return err
	}
	var retiredIDs []string
	var wokeAll []wokeLease
	for _, reg := range regs {
		if reg.Lifecycle.State != StateLive && reg.Lifecycle.SlotReleased {
			continue
		}
		_, woke, cErr := cancelRegistrationTx(ctx, s, tx, reg, OutcomeCanceled, now)
		if cErr != nil {
			return cErr
		}
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
			return err
		}
		retiredIDs = append(retiredIDs, reg.WatchID)
		wokeAll = append(wokeAll, woke...)
	}
	if len(retiredIDs) == 0 && len(canceledLeases) == 0 {
		return nil
	}
	stopped, err := isStoppedOrStopping(ctx, tx, s, owner.SessionID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	NotifyEvents(s)
	for _, wID := range retiredIDs {
		retireWatchRuntime(s, wID)
	}
	for _, leaseID := range canceledLeases {
		s.heap.Remove(KindWaitDeadline, leaseID)
	}
	for _, w := range wokeAll {
		s.heap.Remove(KindWaitDeadline, w.lease.ID)
		if !stopped {
			notifyLeaseWake(s, ctx, w.lease, w.winner)
		}
	}
	return nil
}

func expireSelectedTx(ctx context.Context, s *Store, tx *sql.Tx, regs []Registration, now time.Time) (bool, error) {
	changed := false
	for i, reg := range regs {
		if !expiredAgent(reg, now) {
			continue
		}
		if err := transitionTerminalTx(ctx, tx, reg, OutcomeExpired, now); err != nil {
			return false, err
		}
		if err := publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1); err != nil {
			return false, err
		}
		updated, err := loadRegistrationByIDTx(ctx, tx, reg.WatchID)
		if err != nil {
			return false, err
		}
		regs[i] = updated
		changed = true
	}
	return changed, nil
}

func commitSelection(s *Store, tx *sql.Tx, expired bool) error {
	if err := tx.Commit(); err != nil {
		return err
	}
	if expired {
		NotifyEvents(s)
	}
	return nil
}

// settleDueLease settles an armed wait lease in exact priority order:
// committed pending evidence first, then selected handle expiry, then call timeout.
func settleDueLease(ctx context.Context, s *Store, leaseID string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var sessionID, workerJobID, projectID, deadlineStr string
	err = tx.QueryRowContext(ctx, `SELECT session_id, COALESCE(worker_job_id, ''), project_id, COALESCE(deadline_at, '')
		FROM wait_leases WHERE id = ? AND status = 'armed'`, strings.TrimSpace(leaseID)).Scan(&sessionID, &workerJobID, &projectID, &deadlineStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	regs, err := loadLeaseSelectedRegsTx(ctx, tx, leaseID)
	if err != nil {
		return err
	}
	expired, err := expireSelectedTx(ctx, s, tx, regs, now)
	if err != nil {
		return err
	}

	nowStr := now.UTC().Format(time.RFC3339Nano)
	owner := ScopeOwner(projectID, sessionID, workerJobID)
	if len(regs) > 0 {
		res, ready, err := claimSelectedImmediateTx(ctx, s, tx, owner, regs, DestinationLease, leaseID, now)
		if err != nil {
			return err
		}
		if ready {
			winnerBytes, err := json.Marshal(res.Winner)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx,
				`UPDATE wait_leases SET status = 'resolved', winner_json = ?, updated_at = ?, resolved_at = ? WHERE id = ? AND status = 'armed'`,
				string(winnerBytes), nowStr, nowStr, leaseID)
			if err != nil {
				return err
			}
			if err := commitSelection(s, tx, expired); err != nil {
				return err
			}
			for _, r := range regs {
				if r.Lifecycle.State == StateTerminal {
					retireWatchRuntime(s, r.WatchID)
				}
			}
			if n, _ := result.RowsAffected(); n == 1 {
				s.heap.Remove(KindWaitDeadline, leaseID)
				notifyLeaseWake(s, ctx, awaitstore.Lease{ID: leaseID, SessionID: sessionID, WorkerJobID: workerJobID, ProjectID: projectID}, res.Winner)
			}
			return nil
		}
	}

	var callDeadline time.Time
	if deadlineStr != "" {
		callDeadline, _ = time.Parse(time.RFC3339Nano, deadlineStr)
	}
	if !callDeadline.IsZero() && !callDeadline.After(now) {
		timeoutWinner := awaitstore.Condition{Kind: "timer", Outcome: awaitstore.OutcomeTimedOut}
		if active := activeHandleNames(regs); len(active) > 0 {
			rep, err := json.Marshal(struct {
				ActiveHandles []string `json:"active_handles"`
			}{ActiveHandles: active})
			if err != nil {
				return err
			}
			timeoutWinner.Report = string(rep)
		}
		winnerBytes, err := json.Marshal(timeoutWinner)
		if err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx,
			`UPDATE wait_leases SET status = 'timed_out', winner_json = ?, updated_at = ?, resolved_at = ? WHERE id = ? AND status = 'armed'`,
			string(winnerBytes), nowStr, nowStr, leaseID)
		if err != nil {
			return err
		}
		if err := commitSelection(s, tx, expired); err != nil {
			return err
		}
		if n, _ := result.RowsAffected(); n == 1 {
			s.heap.Remove(KindWaitDeadline, leaseID)
			notifyLeaseWake(s, ctx, awaitstore.Lease{ID: leaseID, SessionID: sessionID, WorkerJobID: workerJobID, ProjectID: projectID}, timeoutWinner)
		}
		return nil
	}

	var nextDue time.Time
	if !callDeadline.IsZero() {
		nextDue = callDeadline
	}
	for _, r := range regs {
		if r.Lifecycle.ExpiresAt.After(now) && (nextDue.IsZero() || r.Lifecycle.ExpiresAt.Before(nextDue)) {
			nextDue = r.Lifecycle.ExpiresAt
		}
	}
	if err := commitSelection(s, tx, expired); err != nil {
		return err
	}
	if !nextDue.IsZero() {
		s.heap.Upsert(KindWaitDeadline, leaseID, nextDue)
	}
	return nil
}

func listDeliveryIDsForWatchTx(ctx context.Context, tx *sql.Tx, watchID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT delivery_id FROM watch_deliveries
		WHERE state = 'committed' AND destination_kind != 'final_receipt'
		  AND EXISTS (SELECT 1 FROM json_each(watch_ids_json) WHERE value = ?)
		ORDER BY created_at ASC`, watchID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func inspectMatchesSummaryTx(ctx context.Context, tx *sql.Tx, watchID string) (*RecordedMatch, []string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT match_id, watch_id, seq, source_kind, source_occurrence_id,
		outcome, evidence_json, COALESCE(retained_ref, ''), restricted, COALESCE(receipt_handle, '')
		FROM watch_matches WHERE watch_id = ? ORDER BY seq DESC`, watchID)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var latest *RecordedMatch
	var refs []string
	seenRefs := map[string]bool{}
	for rows.Next() {
		var m RecordedMatch
		var evidenceStr string
		var restricted int
		if err := rows.Scan(&m.MatchID, &m.WatchID, &m.Seq, &m.SourceKind, &m.OccurrenceID,
			&m.Outcome, &evidenceStr, &m.RetainedRef, &restricted, &m.ReceiptHandle); err != nil {
			return nil, nil, err
		}
		m.Evidence = json.RawMessage(evidenceStr)
		m.Restricted = restricted == 1
		if latest == nil {
			cp := m
			latest = &cp
		}
		if m.RetainedRef != "" && !seenRefs[m.RetainedRef] {
			seenRefs[m.RetainedRef] = true
			refs = append(refs, m.RetainedRef)
		}
	}
	return latest, refs, rows.Err()
}
