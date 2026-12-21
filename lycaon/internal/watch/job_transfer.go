package watch

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

const stateReasonOwnerAccessRevoked = "owner_access_revoked"

// JobTransferReceipt summarizes what happened to a settled job's watches and
// blocking waits when its worker continued into a next round.
type JobTransferReceipt struct {
	CarriedHandles []string
	RevokedHandles []string
	RetiredHandles []string
	CanceledLeases int
}

// TransferJobWatches hands a settled worker job's live subscriptions to the
// next round's job in one atomic step, while retiring round-scoped blocking
// waits and process-handle watches. Subscriptions that fail the next round's
// authority check are ended with a typed reason and deliver nothing further.
func (s *Store) TransferJobWatches(ctx context.Context, sessionID, fromJobID, toJobID string) (JobTransferReceipt, error) {
	if !s.Configured() {
		return JobTransferReceipt{}, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	fromJobID = strings.TrimSpace(fromJobID)
	toJobID = strings.TrimSpace(toJobID)
	if sessionID == "" || fromJobID == "" {
		return JobTransferReceipt{}, nil
	}
	if toJobID == "" || toJobID == fromJobID {
		return JobTransferReceipt{}, s.RetireOwner(ctx, JobOwner(sessionID, fromJobID))
	}

	fromOwner := JobOwner(sessionID, fromJobID)
	candidates, err := loadOwnerRegistrationsSnapshot(ctx, s, fromOwner)
	if err != nil {
		return JobTransferReceipt{}, err
	}

	// Evaluate authority outside the write transaction so authority checkers
	// that query the same SQLite database cannot deadlock on single-conn pools.
	type authOutcome struct {
		allowed bool
		reason  string
	}
	authByWatch := make(map[string]authOutcome, len(candidates))
	for _, reg := range candidates {
		if isProcessBoundWatch(reg) {
			continue
		}
		if reg.Lifecycle.State != StateLive &&
			!(reg.Lifecycle.State == StateTerminal && reg.Lifecycle.Outcome == OutcomeCompleted) {
			continue
		}
		nextReg := reg
		nextReg.Owner.WorkerJobID = toJobID
		nextReg.Owner = nextReg.Owner.Normalized()
		allowed, reason := checkWatchAuthority(s, ctx, nextReg)
		authByWatch[reg.WatchID] = authOutcome{allowed: allowed, reason: reason}
	}

	now := s.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return JobTransferReceipt{}, err
	}
	defer func() { _ = tx.Rollback() }()

	canceledLeases, err := cancelJobWaitLeasesTx(ctx, tx, sessionID, fromJobID, nowStr)
	if err != nil {
		return JobTransferReceipt{}, err
	}
	regs, err := loadOwnerRegistrationsTx(ctx, tx, fromOwner)
	if err != nil {
		return JobTransferReceipt{}, err
	}

	var receipt JobTransferReceipt
	receipt.CanceledLeases = len(canceledLeases)
	var retiredWatchIDs []string
	var transferredWatchIDs []string
	var wokeAll []wokeLease

	for _, reg := range regs {
		if isProcessBoundWatch(reg) {
			if reg.Lifecycle.State != StateLive {
				continue
			}
			_, woke, cErr := cancelRegistrationTx(ctx, s, tx, reg, OutcomeCanceled, now)
			if cErr != nil {
				return JobTransferReceipt{}, cErr
			}
			retiredWatchIDs = append(retiredWatchIDs, reg.WatchID)
			receipt.RetiredHandles = append(receipt.RetiredHandles, reg.Handle)
			wokeAll = append(wokeAll, woke...)
			continue
		}

		carry := reg.Lifecycle.State == StateLive
		if !carry && reg.Lifecycle.State == StateTerminal && reg.Lifecycle.Outcome == OutcomeCompleted {
			pending, pErr := countPendingMatchesTx(ctx, tx, reg.WatchID)
			if pErr != nil {
				return JobTransferReceipt{}, pErr
			}
			carry = pending > 0
		}
		if !carry {
			continue
		}

		auth, checked := authByWatch[reg.WatchID]
		if !checked {
			auth = authOutcome{allowed: true}
		}
		if !auth.allowed {
			woke, rErr := revokeTransferredWatchTx(ctx, s, tx, reg, now)
			if rErr != nil {
				return JobTransferReceipt{}, rErr
			}
			retiredWatchIDs = append(retiredWatchIDs, reg.WatchID)
			receipt.RevokedHandles = append(receipt.RevokedHandles, reg.Handle)
			wokeAll = append(wokeAll, woke...)
			continue
		}

		if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations
			SET worker_job_id = ?, revision = revision + 1, updated_at = ?
			WHERE watch_id = ? AND session_id = ? AND owner_kind = 'job' AND worker_job_id = ?`,
			toJobID, nowStr, reg.WatchID, sessionID, fromJobID,
		); err != nil {
			return JobTransferReceipt{}, err
		}
		nextReg := reg
		nextReg.Owner.WorkerJobID = toJobID
		nextReg.Owner = nextReg.Owner.Normalized()
		publishAgentWatchEventTx(ctx, s, tx, nextReg, reg.Lifecycle.Revision+1)
		transferredWatchIDs = append(transferredWatchIDs, reg.WatchID)
		if reg.Lifecycle.State == StateLive {
			receipt.CarriedHandles = append(receipt.CarriedHandles, reg.Handle)
		}
	}

	if err := tx.Commit(); err != nil {
		return JobTransferReceipt{}, err
	}

	for _, wID := range retiredWatchIDs {
		retireWatchRuntime(s, wID)
	}
	for _, wID := range transferredWatchIDs {
		if s.sampler != nil {
			s.sampler.rebindJobOwner(wID, fromJobID, toJobID)
		}
	}
	for _, leaseID := range canceledLeases {
		s.heap.Remove(KindWaitDeadline, leaseID)
	}
	stopped, _ := s.IsSessionStopped(ctx, sessionID)
	for _, w := range wokeAll {
		s.heap.Remove(KindWaitDeadline, w.lease.ID)
		if !stopped {
			notifyLeaseWake(s, ctx, w.lease, w.winner)
		}
	}
	if len(transferredWatchIDs) > 0 || len(retiredWatchIDs) > 0 {
		NotifyEvents(s)
	}
	return receipt, nil
}

// LiveSubscriptionHandles returns the handles of live non-process subscriptions
// currently owned by owner, in registration order.
func (s *Store) LiveSubscriptionHandles(ctx context.Context, owner Owner) ([]string, error) {
	if !s.Configured() {
		return nil, nil
	}
	owner = owner.Normalized()
	if owner.SessionID == "" {
		return nil, nil
	}
	regs, err := loadOwnerRegistrationsSnapshot(ctx, s, owner)
	if err != nil {
		return nil, err
	}
	var handles []string
	for _, reg := range regs {
		if reg.Lifecycle.State != StateLive || isProcessBoundWatch(reg) {
			continue
		}
		handles = append(handles, reg.Handle)
	}
	return handles, nil
}

func isProcessBoundWatch(reg Registration) bool {
	if strings.TrimSpace(reg.DerivedCommandHandle) != "" {
		return true
	}
	for _, c := range reg.Conditions {
		if c.Kind == ConditionProcessDone || c.Kind == "process_output" {
			return true
		}
	}
	return false
}

func loadOwnerRegistrationsSnapshot(ctx context.Context, s *Store, owner Owner) ([]Registration, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations
		WHERE session_id = ? AND owner_kind = ? AND COALESCE(worker_job_id, '') = ?
		ORDER BY seq ASC`,
		owner.SessionID, string(owner.Kind), owner.WorkerJobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, reg)
	}
	return out, rows.Err()
}

func cancelJobWaitLeasesTx(ctx context.Context, tx *sql.Tx, sessionID, workerJobID, nowStr string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id FROM wait_leases WHERE session_id = ? AND worker_job_id = ? AND status = 'armed'`,
		sessionID, workerJobID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	_ = rows.Close()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx,
			`UPDATE wait_leases SET status = 'canceled', updated_at = ?, resolved_at = ? WHERE id = ? AND status = 'armed'`,
			nowStr, nowStr, id); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM watch_wait_selections WHERE lease_id = ?`,
			id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func revokeTransferredWatchTx(ctx context.Context, s *Store, tx *sql.Tx, reg Registration, now time.Time) ([]wokeLease, error) {
	_, woke, err := cancelRegistrationTx(ctx, s, tx, reg, OutcomeSourceLost, now)
	if err != nil {
		return nil, err
	}
	nowStr := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `UPDATE watch_registrations
		SET state_reason = ?, updated_at = ?
		WHERE watch_id = ?`,
		stateReasonOwnerAccessRevoked, nowStr, reg.WatchID,
	); err != nil {
		return nil, err
	}
	publishAgentWatchEventTx(ctx, s, tx, reg, reg.Lifecycle.Revision+1)
	return woke, nil
}
