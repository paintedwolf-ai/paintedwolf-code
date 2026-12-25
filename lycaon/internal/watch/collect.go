package watch

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
)

// CollectedBatch holds matches reserved for one model request and committed after its response.
type CollectedBatch struct {
	DeliveryID     string                       `json:"delivery_id"`
	RequestKey     string                       `json:"request_key"`
	Matches        []RecordedMatch              `json:"matches"`
	Overflow       *OverflowSummary             `json:"overflow,omitempty"`
	ActiveHandles  []string                     `json:"active_handles,omitempty"`
	DecisionStatus map[string]map[string]string `json:"decision_status,omitempty"`
}

type redactedMatchEvidence struct {
	Kind        string `json:"kind"`
	Outcome     string `json:"outcome"`
	Restricted  bool   `json:"restricted"`
	RetainedRef string `json:"retained_ref"`
	Reason      string `json:"reason,omitempty"`
}

func redactRecordedMatch(m RecordedMatch, watchID string, reason AuthorityReason) RecordedMatch {
	ref := "restricted:" + strings.TrimSpace(watchID)
	m.ReceiptHandle = ""
	m.OccurrenceID = ""
	raw, err := json.Marshal(redactedMatchEvidence{
		Kind:        m.SourceKind,
		Outcome:     string(awaitstore.OutcomeRedacted),
		Restricted:  true,
		RetainedRef: ref,
		Reason:      string(reason),
	})
	if err != nil {
		raw = []byte(`{"outcome":"redacted","restricted":true}`)
	}
	m.Outcome = string(awaitstore.OutcomeRevoked)
	if reason == AuthorityReasonSourceUnchecked {
		m.Outcome = string(awaitstore.OutcomeUnavailable)
	}
	m.Restricted = true
	m.RetainedRef = ref
	m.Evidence = raw
	return m
}

// requestAttemptColumns stores a destination's provider attempt, or NULLs when
// the render belongs to no attempt.
func requestAttemptColumns(destination inject.WatchDestination) (attemptID, iteration any) {
	if destination.Attempt.AttemptID == "" {
		return nil, nil
	}
	return destination.Attempt.AttemptID, destination.Attempt.Iteration
}

// ReserveCollectBatch reserves a bounded batch of pending matches for an eligible model request.
// Replaying the same destination key returns the identical frozen batch.
func ReserveCollectBatch(ctx context.Context, s *Store, owner Owner, destination inject.WatchDestination) (CollectedBatch, bool, error) {
	if !s.Configured() {
		return CollectedBatch{}, false, nil
	}
	owner = owner.Normalized()
	requestKey := strings.TrimSpace(destination.Key)
	if owner.SessionID == "" || requestKey == "" {
		return CollectedBatch{}, false, nil
	}
	now := s.clock.Now()
	nowStr := now.UTC().Format(time.RFC3339Nano)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return CollectedBatch{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	if stopped, err := isStoppedTx(ctx, tx, owner.SessionID); err != nil || stopped || isTreeStopping(s, owner.SessionID) {
		return CollectedBatch{}, false, err
	}
	if existing, ok, err := findRequestBatchTx(ctx, tx, owner, requestKey); err != nil || ok {
		if err != nil {
			return CollectedBatch{}, false, err
		}
		if hidden, err := filterDeliveryTx(ctx, s, tx, owner, existing.Matches, existing.DecisionStatus); err != nil {
			return CollectedBatch{}, false, err
		} else if hidden {
			existing.Overflow = nil
		}
		if err := tx.Commit(); err != nil {
			return CollectedBatch{}, false, err
		}
		return existing, len(existing.Matches) > 0, nil
	}

	regs, err := loadOwnerRegistrationsTx(ctx, tx, owner)
	if err != nil {
		return CollectedBatch{}, false, err
	}
	var claimed []RecordedMatch
	var matchIDs, watchIDs []string
	var overflow *OverflowSummary
	var decisionStatus map[string]map[string]string
	retiredAdmitted := false
	usedBytes := 0

	for _, reg := range regs {
		pending, err := loadPendingMatchesTx(ctx, tx, reg.WatchID)
		if err != nil {
			return CollectedBatch{}, false, err
		}
		if len(pending) == 0 {
			continue
		}
		may := matchAuthority(ctx, s, reg)
		if overflow != nil && reg.Lifecycle.Overflow != nil {
			continue
		}
		tookFromWatch := false
		for _, m := range pending {
			// What cannot be checked now stays pending and holds back nothing else.
			answer := may(m.SourceKind)
			if errors.Is(answer.err, ErrSourceUnchecked) {
				continue
			}
			if answer.err != nil {
				return CollectedBatch{}, false, answer.err
			}
			hasClaim, alreadyAdmitted, existingReceipt, err := presentationClaimStateTx(ctx, tx, owner, m.OccurrenceID)
			if err != nil {
				return CollectedBatch{}, false, err
			}
			if alreadyAdmitted {
				if err := retireAdmittedPendingMatchTx(ctx, tx, &reg, m.MatchID, existingReceipt, nowStr); err != nil {
					return CollectedBatch{}, false, err
				}
				retiredAdmitted = true
				continue
			}
			m.Handle = reg.Handle
			m.SharedPresentation = hasClaim
			if !answer.allowed || m.Restricted {
				m = redactRecordedMatch(m, reg.WatchID, answer.reason)
			}
			entryBytes := len(m.Evidence) + 64
			if len(claimed) > 0 && usedBytes+entryBytes > MaxBatchBytes {
				break
			}
			claimed = append(claimed, m)
			matchIDs = append(matchIDs, m.MatchID)
			usedBytes += entryBytes
			tookFromWatch = true
		}
		if tookFromWatch {
			if reg.Lifecycle.Overflow != nil {
				if allowed, _, err := everyCondition(reg, may); err != nil {
					return CollectedBatch{}, false, err
				} else if allowed {
					overflow = reg.Lifecycle.Overflow
				}
			}
			watchIDs = append(watchIDs, reg.WatchID)
			if ds := extractDecisionStatusMap(reg.Cursors); len(ds) > 0 && may("").allowed {
				if decisionStatus == nil {
					decisionStatus = make(map[string]map[string]string)
				}
				decisionStatus[reg.Handle] = ds
			}
		}
	}
	if len(claimed) == 0 {
		if retiredAdmitted {
			if err := tx.Commit(); err != nil {
				return CollectedBatch{}, false, err
			}
		}
		return CollectedBatch{}, false, nil
	}
	if err := mintMatchReceiptsTx(ctx, s, tx, owner.SessionID, owner.ProjectID, claimed); err != nil {
		return CollectedBatch{}, false, err
	}

	deliveryID := uuid.NewString()
	for _, id := range matchIDs {
		if _, err := tx.ExecContext(ctx,
			`UPDATE watch_matches SET reservation_state = 'reserved', delivery_id = ? WHERE match_id = ? AND reservation_state = 'pending'`,
			deliveryID, id); err != nil {
			return CollectedBatch{}, false, err
		}
	}
	batch := CollectedBatch{
		DeliveryID:     deliveryID,
		RequestKey:     requestKey,
		Matches:        claimed,
		Overflow:       overflow,
		ActiveHandles:  activeHandleNames(regs),
		DecisionStatus: decisionStatus,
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
	attemptID, iteration := requestAttemptColumns(destination)
	if _, err := tx.ExecContext(ctx, `INSERT INTO watch_deliveries
		(delivery_id, session_id, worker_job_id, destination_kind, destination_id, request_attempt_id, request_iteration, match_ids_json, watch_ids_json, payload_json, state, created_at)
		VALUES (?, ?, NULLIF(?, ''), 'request', ?, ?, ?, ?, ?, ?, 'reserved', ?)`,
		deliveryID, owner.SessionID, owner.WorkerJobID, requestKey, attemptID, iteration,
		string(mJSON), string(wJSON), string(pJSON), nowStr); err != nil {
		return CollectedBatch{}, false, err
	}
	for _, m := range claimed {
		if m.SharedPresentation {
			if err := promoteExistingPresentationClaimTx(ctx, tx, owner, m.OccurrenceID, ClaimCollectedFrame, deliveryID); err != nil {
				return CollectedBatch{}, false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return CollectedBatch{}, false, err
	}
	return batch, true, nil
}

// CommitCollectBatch marks a reserved request batch delivered after the model response succeeds.
func CommitCollectBatch(ctx context.Context, s *Store, sessionID, deliveryID string) error {
	if !s.Configured() || strings.TrimSpace(deliveryID) == "" {
		return nil
	}
	nowStr := s.clock.Now().UTC().Format(time.RFC3339Nano)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if stopped, err := isStoppedTx(ctx, tx, sessionID); err != nil || stopped || isTreeStopping(s, sessionID) {
		return err
	}
	var watchIDsJSON, payloadJSON, workerJobID, state string
	err = tx.QueryRowContext(ctx,
		`SELECT watch_ids_json, payload_json, COALESCE(worker_job_id, ''), state FROM watch_deliveries WHERE delivery_id = ? AND session_id = ? AND destination_kind='request'`,
		strings.TrimSpace(deliveryID), strings.TrimSpace(sessionID)).Scan(&watchIDsJSON, &payloadJSON, &workerJobID, &state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "reserved") {
		return nil
	}
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_matches SET reservation_state = 'delivered' WHERE delivery_id = ? AND reservation_state = 'reserved'`,
		deliveryID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_deliveries SET state = 'committed', committed_at = ? WHERE delivery_id = ?`,
		nowStr, deliveryID); err != nil {
		return err
	}
	diagEnabled := s.diagnostics.Enabled()
	var watchIDs []string
	if err := json.Unmarshal([]byte(watchIDsJSON), &watchIDs); err != nil {
		return err
	}
	var regOwners map[string]regOwnerFact
	if diagEnabled {
		regOwners = make(map[string]regOwnerFact, len(watchIDs))
	}
	for _, wID := range watchIDs {
		reg, err := loadRegistrationByIDTx(ctx, tx, wID)
		if err != nil {
			return err
		} else {
			if diagEnabled {
				regOwners[reg.WatchID] = regOwnerFact{
					watchID:     reg.WatchID,
					handle:      reg.Handle,
					sessionID:   reg.Owner.SessionID,
					workerJobID: reg.Owner.WorkerJobID,
				}
			}
			if err := releaseTerminalSlotTx(ctx, tx, &reg, nowStr); err != nil {
				return err
			}
		}
	}
	owner := SessionOwner(sessionID)
	if workerJobID != "" {
		owner = JobOwner(sessionID, workerJobID)
	}
	var batch CollectedBatch
	if err := json.Unmarshal([]byte(payloadJSON), &batch); err != nil {
		return err
	}
	if err := acknowledgeOverflowTx(ctx, tx, batch.Overflow); err != nil {
		return err
	}
	for _, m := range batch.Matches {
		if err := admitPresentation(ctx, tx, owner, m.OccurrenceID, deliveryID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if diagEnabled {
		observeCommittedDeliveryBoundary(s, s.diagnostics, sessionID, workerJobID, deliveryID, "collected_frame", false, regOwners, nil, batch, s.clock.Now().UTC())
	}
	return nil
}

// ReleaseCollectBatch releases an uncommitted request reservation on render failure or turn abort.
func ReleaseCollectBatch(ctx context.Context, s *Store, sessionID, deliveryID string) error {
	if !s.Configured() || strings.TrimSpace(deliveryID) == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var state, workerJobID string
	err = tx.QueryRowContext(ctx,
		`SELECT state, COALESCE(worker_job_id, '') FROM watch_deliveries WHERE delivery_id = ? AND session_id = ? AND destination_kind='request'`,
		strings.TrimSpace(deliveryID), strings.TrimSpace(sessionID)).Scan(&state, &workerJobID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state != "reserved") {
		return nil
	}
	if err != nil {
		return err
	}
	if err := releaseReservationTx(ctx, tx, sessionID, deliveryID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if workerJobID == "" {
		s.OfferAmbientWake(sessionID)
	}
	return nil
}

// HasActionableWatches reports whether owner still has live watches or undrained matches after any active reservation.
func HasActionableWatches(ctx context.Context, s *Store, owner Owner) (bool, error) {
	if !s.Configured() {
		return false, nil
	}
	owner = owner.Normalized()
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM watch_registrations wr
		WHERE wr.session_id = ? AND wr.owner_kind = ? AND COALESCE(wr.worker_job_id, '') = ?
		  AND (wr.state = 'live' OR EXISTS (
		      SELECT 1 FROM watch_matches wm WHERE wm.watch_id = wr.watch_id AND wm.reservation_state = 'pending'
		  ))`,
		owner.SessionID, string(owner.Kind), owner.WorkerJobID).Scan(&count)
	return count > 0, err
}

// presentMatches returns consumer-facing observations from matches, collapsing
// duplicate watches that share one producer presentation claim while preserving
// independent watch-local observations.
func presentMatches(matches []RecordedMatch) []RecordedMatch {
	out := make([]RecordedMatch, 0, len(matches))
	seenShared := map[string]bool{}
	for _, m := range matches {
		if m.SharedPresentation {
			if occ := strings.TrimSpace(m.OccurrenceID); occ != "" {
				if seenShared[occ] {
					continue
				}
				seenShared[occ] = true
			}
		}
		out = append(out, m)
	}
	return out
}

// PresentedMatches returns the consumer-facing observations in batch.
func PresentedMatches(batch CollectedBatch) []RecordedMatch {
	return presentMatches(batch.Matches)
}

// FormatCollectedBatch formats a reserved watch batch as a trusted host block.
func FormatCollectedBatch(batch CollectedBatch) string {
	presented := PresentedMatches(batch)
	if len(presented) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Watch observations (receipt %s):", batch.DeliveryID)
	for _, m := range presented {
		if h := strings.TrimSpace(m.ReceiptHandle); h != "" {
			fmt.Fprintf(&b, "\n- [%s] %s", h, FormatDeliveredMatch(m))
		} else {
			fmt.Fprintf(&b, "\n- %s", FormatDeliveredMatch(m))
		}
	}
	if batch.Overflow != nil && batch.Overflow.CompactedCount > 0 {
		fmt.Fprintf(&b, "\n- compacted: %d earlier matches (seq %d..%d, outcomes=%s, had_failure=%v, had_recovery=%v)",
			batch.Overflow.CompactedCount, batch.Overflow.FirstSeq, batch.Overflow.LastSeq,
			strings.Join(batch.Overflow.Outcomes, ","), batch.Overflow.HadFailure, batch.Overflow.HadRecovery)
	}
	if len(batch.DecisionStatus) > 0 {
		if rawStatus, err := json.Marshal(batch.DecisionStatus); err == nil {
			fmt.Fprintf(&b, "\n- decision_status: %s", string(rawStatus))
		}
	}
	return b.String()
}

func findRequestBatchTx(ctx context.Context, tx *sql.Tx, owner Owner, requestKey string) (CollectedBatch, bool, error) {
	var payload, state string
	err := tx.QueryRowContext(ctx,
		`SELECT payload_json, state FROM watch_deliveries WHERE session_id = ? AND destination_kind = 'request' AND destination_id = ? AND COALESCE(worker_job_id,'')=?`,
		owner.SessionID, requestKey, owner.WorkerJobID).Scan(&payload, &state)
	if errors.Is(err, sql.ErrNoRows) || state == "released" {
		return CollectedBatch{}, false, nil
	}
	if err != nil {
		return CollectedBatch{}, false, err
	}
	var batch CollectedBatch
	if err := json.Unmarshal([]byte(payload), &batch); err != nil {
		return CollectedBatch{}, false, err
	}
	return batch, true, nil
}

func loadOwnerRegistrationsTx(ctx context.Context, tx *sql.Tx, owner Owner) ([]Registration, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+registrationColumns+` FROM watch_registrations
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
