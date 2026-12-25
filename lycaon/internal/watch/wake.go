package watch

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
)

// AmbientWakeGate evaluates session and workflow eligibility before admitting an ambient wake turn.
type AmbientWakeGate struct {
	// QueryFires reports whether a fire of a query subscription owes the session
	// a turn and no wait holds it. Without it, only matches wake.
	QueryFires      func(ctx context.Context, sessionID string) (bool, error)
	SessionEligible func(ctx context.Context, sessionID string) (eligible bool, retryable bool)
	WorkflowAdmit   func(ctx context.Context, sessionID string) (allow bool, hasWorkflow bool)
	DispatchTurn    func(ctx context.Context, sessionID, submissionID, text string, admission *sessionstore.SubmissionAdmission) error
}

var errWakeWithdrawn = errors.New("ambient wake withdrawn")

// TryScheduleAmbientWake reserves at most one ambient wake batch for sessionID within the rolling hourly budget.
func TryScheduleAmbientWake(ctx context.Context, s *Store, sessionID string, gate AmbientWakeGate) (bool, error) {
	if !s.Configured() || gate.DispatchTurn == nil {
		return false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || isTreeStopping(s, sessionID) {
		return false, nil
	}
	if !s.wakes.begin(sessionID) {
		return false, nil
	}
	defer s.wakes.finish(sessionID)
	if gate.SessionEligible != nil {
		eligible, _ := gate.SessionEligible(ctx, sessionID)
		if !eligible {
			return false, nil
		}
	}

	fires := false
	if gate.QueryFires != nil {
		var err error
		if fires, err = gate.QueryFires(ctx, sessionID); err != nil {
			return false, err
		}
	}
	now := s.clock.Now()
	batch, retryAt, hasWork, err := prepareAmbientWakeBatch(ctx, s, sessionID, now, fires)
	if err != nil || !hasWork {
		return false, err
	}
	if !retryAt.IsZero() {
		s.heap.Upsert(KindWakeRetry, sessionID, retryAt)
		return false, nil
	}

	if ok, err := authorizeWakeBatch(ctx, s, batch); !ok || err != nil {
		return false, errors.Join(err, releaseAmbientWakeBatch(context.WithoutCancel(ctx), s, sessionID, batch.DeliveryID))
	}
	admitted := false
	var observe func()
	err = gate.DispatchTurn(ctx, sessionID, batch.DeliveryID, FormatCollectedBatch(batch), &sessionstore.SubmissionAdmission{
		Eligible: func(ctx context.Context) bool {
			if gate.SessionEligible != nil {
				if ok, _ := gate.SessionEligible(ctx, sessionID); !ok {
					return false
				}
			}
			if gate.WorkflowAdmit == nil {
				return true
			}
			allowed, _ := gate.WorkflowAdmit(ctx, sessionID)
			return allowed
		},
		BeforeCommit: func(ctx context.Context, tx *sql.Tx) error {
			var err error
			observe, err = commitAmbientWakeTx(ctx, s, tx, sessionID, batch)
			return err
		},
		AfterCommit: func() error {
			admitted = true
			if observe != nil {
				observe()
			}
			return nil
		},
	})
	if admitted {
		return true, err
	}
	if errors.Is(err, errWakeWithdrawn) {
		// Reconcile grants after rollback. A revocation during admission must
		// close its source before the remaining demand is offered again.
		_, err = authorizeWakeBatch(ctx, s, batch)
	}
	return false, errors.Join(err, releaseAmbientWakeBatch(context.WithoutCancel(ctx), s, sessionID, batch.DeliveryID))
}

// WithdrawAmbientWakeIfNoDemand releases a queued ambient batch when no live/pending wake watch remains.
func WithdrawAmbientWakeIfNoDemand(ctx context.Context, s *Store, sessionID string) error {
	if !s.Configured() {
		return nil
	}
	sessionID = strings.TrimSpace(sessionID)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var demand int
	if err := tx.QueryRowContext(ctx, ambientWakeDemandSQL, sessionID).Scan(&demand); err != nil {
		return err
	}
	if demand > 0 {
		s.OfferAmbientWake(sessionID)
		return nil
	}
	var queuedID sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT queued_wake_batch_id FROM watch_session_state WHERE session_id = ?`, sessionID).Scan(&queuedID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (!queuedID.Valid || queuedID.String == "")) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := releaseReservationTx(ctx, tx, sessionID, queuedID.String); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.heap.Remove(KindWakeRetry, sessionID)
	return nil
}

func prepareAmbientWakeBatch(ctx context.Context, s *Store, sessionID string, now time.Time, fires bool) (CollectedBatch, time.Time, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	var stoppedAt, admissionsJSON, queuedID sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT stopped_at, wake_admissions_json, queued_wake_batch_id FROM watch_session_state WHERE session_id = ?`,
		sessionID).Scan(&stoppedAt, &admissionsJSON, &queuedID); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return CollectedBatch{}, time.Time{}, false, err
	}
	if stoppedAt.Valid && stoppedAt.String != "" {
		return CollectedBatch{}, time.Time{}, false, nil
	}
	// A queued reservation can predate an armed lease or a grant change.
	// Release and select again under this transaction before offering a prompt.
	if queuedID.Valid && queuedID.String != "" {
		if err := releaseReservationTx(ctx, tx, sessionID, queuedID.String); err != nil {
			return CollectedBatch{}, time.Time{}, false, err
		}
	}
	armed, err := sessionWaitArmedTx(ctx, tx, sessionID)
	if err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	if armed {
		return CollectedBatch{}, time.Time{}, false, tx.Commit()
	}

	hasWakePending, err := hasPendingWakeMatchesTx(ctx, tx, sessionID)
	if err == nil && !hasWakePending && !fires {
		return CollectedBatch{}, time.Time{}, false, tx.Commit()
	}
	if err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}

	if err := ensureSessionStateTx(ctx, tx, sessionID); err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	pruned, retryAt := checkHourlyWakeBudget(admissionsJSON.String, now)
	prunedBytes, err := json.Marshal(pruned)
	if err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	if !retryAt.IsZero() {
		retryStr := retryAt.UTC().Format(time.RFC3339Nano)
		if _, err := tx.ExecContext(ctx,
			`UPDATE watch_session_state SET wake_admissions_json = ?, wake_retry_due_at = ? WHERE session_id = ?`,
			string(prunedBytes), retryStr, sessionID); err != nil {
			return CollectedBatch{}, time.Time{}, false, err
		}
		if err := tx.Commit(); err != nil {
			return CollectedBatch{}, time.Time{}, false, err
		}
		return CollectedBatch{}, retryAt, true, nil
	}

	batch, ok, err := reserveWakeMatchesTx(ctx, s, tx, sessionID, now, fires)
	if err == nil && !ok {
		return CollectedBatch{}, time.Time{}, false, tx.Commit()
	}
	if err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_session_state SET wake_admissions_json = ?, wake_retry_due_at = NULL, queued_wake_batch_id = ? WHERE session_id = ?`,
		string(prunedBytes), batch.DeliveryID, sessionID); err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return CollectedBatch{}, time.Time{}, false, err
	}
	return batch, time.Time{}, true, nil
}

func hasPendingWakeMatchesTx(ctx context.Context, tx *sql.Tx, sessionID string) (bool, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM watch_registrations wr
		JOIN watch_matches wm ON wm.watch_id = wr.watch_id
		WHERE wr.session_id = ? AND wr.owner_kind = 'session' AND wr.delivery = 'wake' AND wm.reservation_state = 'pending'`,
		sessionID).Scan(&n)
	return n > 0, err
}

func checkHourlyWakeBudget(rawJSON string, now time.Time) ([]string, time.Time) {
	var stamps []string
	if rawJSON != "" {
		_ = json.Unmarshal([]byte(rawJSON), &stamps)
	}
	cutoff := now.Add(-time.Hour)
	var kept []string
	var earliest time.Time
	for _, s := range stamps {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil || !t.After(cutoff) {
			continue
		}
		kept = append(kept, t.UTC().Format(time.RFC3339Nano))
		if earliest.IsZero() || t.Before(earliest) {
			earliest = t
		}
	}
	if len(kept) >= DefaultHourlyWakeBudget {
		return kept, earliest.Add(time.Hour)
	}
	return kept, time.Time{}
}

func reserveWakeMatchesTx(ctx context.Context, s *Store, tx *sql.Tx, sessionID string, now time.Time, fires bool) (CollectedBatch, bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations
		WHERE session_id = ? AND owner_kind = 'session' ORDER BY (delivery='wake') DESC,seq ASC`, sessionID)
	if err != nil {
		return CollectedBatch{}, false, err
	}
	defer func() { _ = rows.Close() }()
	var regs []Registration
	for rows.Next() {
		reg, err := scanRegistration(rows)
		if err != nil {
			return CollectedBatch{}, false, err
		}
		regs = append(regs, reg)
	}
	if err := rows.Err(); err != nil {
		return CollectedBatch{}, false, err
	}
	_ = rows.Close()

	var claimed []RecordedMatch
	var matchIDs, watchIDs []string
	var overflow *OverflowSummary
	owner := SessionOwner(sessionID)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	usedBytes := 0
	for _, reg := range regs {
		if len(claimed) == 0 && reg.Lifecycle.Delivery != DeliveryWake {
			break
		}
		pending, err := loadPendingMatchesTx(ctx, tx, reg.WatchID)
		if err != nil {
			return CollectedBatch{}, false, err
		}
		if len(pending) == 0 {
			continue
		}
		if allowed, _, err := checkWatchAuthority(s, ctx, reg); err != nil {
			return CollectedBatch{}, false, err
		} else if !allowed {
			continue
		}
		if overflow != nil && reg.Lifecycle.Overflow != nil {
			continue
		}
		took := false
		for _, m := range pending {
			if m.Restricted {
				continue
			}
			shownBy, shown, err := shownTx(ctx, tx, owner, m)
			if err != nil {
				return CollectedBatch{}, false, err
			}
			if shown {
				if err := retireShownMatchTx(ctx, tx, &reg, m.MatchID, shownBy, nowStr); err != nil {
					return CollectedBatch{}, false, err
				}
				continue
			}
			m.Handle = reg.Handle
			m.SharedPresentation = tellsOfFinish(m)
			entryBytes := len(m.Evidence) + 64
			if len(claimed) > 0 && usedBytes+entryBytes > MaxBatchBytes {
				break
			}
			claimed = append(claimed, m)
			matchIDs = append(matchIDs, m.MatchID)
			usedBytes += entryBytes
			took = true
		}
		if took {
			if reg.Lifecycle.Overflow != nil {
				overflow = reg.Lifecycle.Overflow
			}
			watchIDs = append(watchIDs, reg.WatchID)
		}
	}
	if len(claimed) == 0 && !fires {
		return CollectedBatch{}, false, nil
	}
	projectID := ""
	if len(regs) > 0 {
		projectID = regs[0].Owner.ProjectID
	}
	if err := mintMatchReceiptsTx(ctx, s, tx, sessionID, projectID, claimed); err != nil {
		return CollectedBatch{}, false, err
	}
	deliveryID := uuid.NewString()
	for _, id := range matchIDs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE watch_matches SET reservation_state = 'reserved', delivery_id = ? WHERE match_id = ?`,
			deliveryID, id); err != nil {
			return CollectedBatch{}, false, err
		}
	}
	batch := CollectedBatch{
		DeliveryID:    deliveryID,
		RequestKey:    deliveryID,
		Matches:       claimed,
		Overflow:      overflow,
		ActiveHandles: activeHandleNames(regs),
		QueryFires:    fires,
	}
	mJSON, err := json.Marshal(matchIDs)
	if err != nil {
		return CollectedBatch{}, false, err
	}
	wJSON, err := json.Marshal(watchIDs)
	if err != nil {
		return CollectedBatch{}, false, err
	}
	pJSON, err := json.Marshal(batch)
	if err != nil {
		return CollectedBatch{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_deliveries
		(delivery_id, session_id, destination_kind, destination_id, match_ids_json, watch_ids_json, payload_json, state, created_at)
		VALUES (?, ?, 'ambient_wake', ?, ?, ?, ?, 'reserved', ?)`,
		deliveryID, sessionID, deliveryID, string(mJSON), string(wJSON), string(pJSON), nowStr); err != nil {
		return CollectedBatch{}, false, err
	}
	return batch, true, nil
}

func releaseAmbientWakeBatch(ctx context.Context, s *Store, sessionID, deliveryID string) error {
	if !s.Configured() || deliveryID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := releaseReservationTx(ctx, tx, sessionID, deliveryID); err != nil {
		return err
	}
	return tx.Commit()
}

func reserveHourlyWakeTx(ctx context.Context, tx *sql.Tx, sessionID string, now time.Time) (bool, time.Time, error) {
	if err := ensureSessionStateTx(ctx, tx, sessionID); err != nil {
		return false, time.Time{}, err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT wake_admissions_json FROM watch_session_state WHERE session_id = ?`, sessionID).Scan(&raw); err != nil {
		return false, time.Time{}, err
	}
	kept, retryAt := checkHourlyWakeBudget(raw, now)
	if !retryAt.IsZero() {
		return false, retryAt, nil
	}
	kept = append(kept, now.UTC().Format(time.RFC3339Nano))
	encoded, err := json.Marshal(kept)
	if err != nil {
		return false, time.Time{}, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE watch_session_state SET wake_admissions_json = ? WHERE session_id = ?`, string(encoded), sessionID)
	return err == nil, time.Time{}, err
}

//go:embed ambient_wake_demand.sql
var ambientWakeDemandSQL string
