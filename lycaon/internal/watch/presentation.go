package watch

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

type PresentationKind string

const (
	ClaimDirectWait     PresentationKind = "direct_wait"
	ClaimWatchEvidence  PresentationKind = "watch_evidence"
	ClaimCollectedFrame PresentationKind = "collected_frame"
	ClaimFallbackKick   PresentationKind = "fallback_kick"
)

// SessionOwner returns the session-level watch owner for sessionID.
func SessionOwner(sessionID string) Owner {
	return Owner{Kind: OwnerSession, SessionID: sessionID}.Normalized()
}

// JobOwner returns the worker-job watch owner for sessionID and workerJobID.
func JobOwner(sessionID, workerJobID string) Owner {
	return Owner{Kind: OwnerJob, SessionID: sessionID, WorkerJobID: workerJobID}.Normalized()
}

// PresentationDecision describes how one producer occurrence may be presented to a destination.
type PresentationDecision struct {
	Granted           bool
	TransferredKick   bool
	AlreadyAdmitted   bool
	ExistingClaimKind PresentationKind
	ExistingReceiptID string
}

// ClaimPresentation records or transfers a single presentation claim per destination and producer occurrence.
func ClaimPresentation(
	ctx context.Context,
	s *Store,
	owner Owner,
	occurrenceID string,
	kind PresentationKind,
	admitted bool,
	receiptID string,
) (PresentationDecision, error) {
	if !s.Configured() {
		return PresentationDecision{Granted: true}, nil
	}
	owner = owner.Normalized()
	occurrenceID = strings.TrimSpace(occurrenceID)
	if owner.SessionID == "" || occurrenceID == "" {
		return PresentationDecision{Granted: true}, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PresentationDecision{}, err
	}
	defer func() { _ = tx.Rollback() }()

	decision, err := claimPresentationTx(ctx, tx, s.clock.Now(), owner, occurrenceID, kind, admitted, receiptID)
	if err != nil {
		return PresentationDecision{}, err
	}
	return decision, tx.Commit()
}
func presentationScope(owner Owner) string {
	owner = owner.Normalized()
	if owner.WorkerJobID != "" {
		return "job:" + owner.WorkerJobID
	}
	return owner.Destination()
}

func claimPresentationTx(ctx context.Context, tx *sql.Tx, now time.Time, owner Owner, occurrenceID string, kind PresentationKind, admitted bool, receiptID string) (PresentationDecision, error) {
	if strings.TrimSpace(occurrenceID) == "" {
		return PresentationDecision{Granted: true}, nil
	}
	owner = owner.Normalized()
	scope := presentationScope(owner)
	nowStr := now.UTC().Format(time.RFC3339Nano)
	desiredState := "queued"
	if admitted {
		desiredState = "admitted"
	}

	var existingID, existingKind, existingState, existingReceipt string
	err := tx.QueryRowContext(ctx, `SELECT claim_id, claim_kind, state, receipt_id
		FROM watch_presentation_claims
		WHERE session_id = ? AND destination_scope = ? AND producer_occurrence_id = ?`,
		owner.SessionID, scope, occurrenceID).Scan(&existingID, &existingKind, &existingState, &existingReceipt)
	if errors.Is(err, sql.ErrNoRows) {
		transferredKick := false
		if kind != ClaimFallbackKick && scope != "session" {
			res, delErr := tx.ExecContext(ctx, `DELETE FROM watch_presentation_claims
				WHERE session_id = ? AND destination_scope = 'session'
				  AND producer_occurrence_id = ? AND claim_kind = ? AND state = 'queued'`,
				owner.SessionID, occurrenceID, string(ClaimFallbackKick))
			if delErr != nil {
				return PresentationDecision{}, delErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				transferredKick = true
			}
		}
		claimID := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `INSERT INTO watch_presentation_claims
			(claim_id, session_id, worker_job_id, destination_scope, producer_occurrence_id, claim_kind, state, receipt_id, created_at)
			VALUES (?, ?, NULLIF(?, ''), ?, ?, ?, ?, ?, ?)`,
			claimID, owner.SessionID, owner.WorkerJobID, scope, occurrenceID,
			string(kind), desiredState, strings.TrimSpace(receiptID), nowStr); err != nil {
			return PresentationDecision{}, err
		}
		return PresentationDecision{Granted: true, TransferredKick: transferredKick}, nil
	}
	if err != nil {
		return PresentationDecision{}, err
	}

	if existingState == "admitted" {
		return PresentationDecision{
			Granted:           false,
			AlreadyAdmitted:   true,
			ExistingClaimKind: PresentationKind(existingKind),
			ExistingReceiptID: existingReceipt,
		}, nil
	}

	// A queued fallback kick yields its claim to an explicit watch, collected frame or direct wait.
	if existingKind == string(ClaimFallbackKick) && kind != ClaimFallbackKick {
		nextReceipt := strings.TrimSpace(receiptID)
		if nextReceipt == "" {
			nextReceipt = existingReceipt
		}
		if _, err := tx.ExecContext(ctx, `UPDATE watch_presentation_claims
			SET claim_kind = ?, state = ?, receipt_id = ?
			WHERE claim_id = ?`,
			string(kind), desiredState, nextReceipt, existingID); err != nil {
			return PresentationDecision{}, err
		}
		return PresentationDecision{Granted: true, TransferredKick: true}, nil
	}

	// A queued watch claim and collected frame share ownership, and queued claims promote in place.
	if kind != ClaimFallbackKick && (existingKind == string(kind) ||
		existingKind == string(ClaimWatchEvidence) ||
		existingKind == string(ClaimCollectedFrame)) {
		nextReceipt := strings.TrimSpace(receiptID)
		if nextReceipt == "" {
			nextReceipt = existingReceipt
		}
		if _, err := tx.ExecContext(ctx, `UPDATE watch_presentation_claims
			SET claim_kind = ?, state = ?, receipt_id = ? WHERE claim_id = ?`,
			string(kind), desiredState, nextReceipt, existingID); err != nil {
			return PresentationDecision{}, err
		}
		return PresentationDecision{Granted: true}, nil
	}

	return PresentationDecision{
		Granted:           false,
		ExistingClaimKind: PresentationKind(existingKind),
		ExistingReceiptID: existingReceipt,
	}, nil
}

// MarkPresentationAdmittedByHandle marks any queued fallback kick for handle admitted with receiptID.
func MarkPresentationAdmittedByHandle(ctx context.Context, s *Store, sessionID, handle, receiptID string) error {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(handle) == "" {
		return nil
	}
	prefix := "process_done:" + strings.TrimSpace(handle)
	_, err := s.db.ExecContext(ctx, `UPDATE watch_presentation_claims
		SET state = 'admitted', receipt_id = CASE WHEN ? != '' THEN ? ELSE receipt_id END
		WHERE session_id = ? AND claim_kind = 'fallback_kick' AND state = 'queued'
		  AND (producer_occurrence_id = ? OR producer_occurrence_id LIKE ?)`,
		strings.TrimSpace(receiptID), strings.TrimSpace(receiptID),
		strings.TrimSpace(sessionID), prefix, prefix+":%")
	return err
}

// promoteExistingPresentationClaimTx promotes an existing queued producer claim
// (watch_evidence, collected_frame, or fallback_kick) without creating a new
// claim row for watch-local occurrences that no producer claimed.
func promoteExistingPresentationClaimTx(ctx context.Context, tx *sql.Tx, owner Owner, occurrenceID string, kind PresentationKind, receiptID string) error {
	occ := strings.TrimSpace(occurrenceID)
	if occ == "" {
		return nil
	}
	owner = owner.Normalized()
	scope := presentationScope(owner)
	_, err := tx.ExecContext(ctx, `UPDATE watch_presentation_claims
		SET claim_kind = ?, receipt_id = CASE WHEN ? != '' THEN ? ELSE receipt_id END
		WHERE session_id = ? AND destination_scope = ? AND producer_occurrence_id = ? AND state = 'queued'`,
		string(kind), strings.TrimSpace(receiptID), strings.TrimSpace(receiptID),
		owner.SessionID, scope, occ)
	return err
}

func presentationClaimStateTx(ctx context.Context, tx *sql.Tx, owner Owner, occurrenceID string) (exists bool, admitted bool, receiptID string, err error) {
	occ := strings.TrimSpace(occurrenceID)
	if occ == "" {
		return false, false, "", nil
	}
	owner = owner.Normalized()
	scope := presentationScope(owner)
	var state string
	err = tx.QueryRowContext(ctx, `SELECT state, COALESCE(receipt_id, '')
		FROM watch_presentation_claims
		WHERE session_id = ? AND destination_scope = ? AND producer_occurrence_id = ?`,
		owner.SessionID, scope, occ).Scan(&state, &receiptID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, "", nil
	}
	if err != nil {
		return false, false, "", err
	}
	return true, state == "admitted", receiptID, nil
}

func retireAdmittedPendingMatchTx(ctx context.Context, tx *sql.Tx, reg *Registration, matchID, receiptID, nowStr string) error {
	if _, err := tx.ExecContext(ctx,
		`UPDATE watch_matches SET reservation_state = 'delivered', delivery_id = NULLIF(?, ''), retained_ref = CASE WHEN COALESCE(retained_ref, '') = '' THEN ? ELSE retained_ref END WHERE match_id = ? AND reservation_state = 'pending'`,
		strings.TrimSpace(receiptID), strings.TrimSpace(receiptID), matchID); err != nil {
		return err
	}
	return releaseTerminalSlotTx(ctx, tx, reg, nowStr)
}

func admitPresentation(ctx context.Context, tx *sql.Tx, owner Owner, occurrenceID, receiptID string) error {
	occ := strings.TrimSpace(occurrenceID)
	if occ == "" {
		return nil
	}
	owner = owner.Normalized()
	scope := presentationScope(owner)
	_, err := tx.ExecContext(ctx, `UPDATE watch_presentation_claims
		SET state = 'admitted', receipt_id = CASE WHEN ? != '' THEN ? ELSE receipt_id END
		WHERE session_id = ? AND destination_scope = ? AND producer_occurrence_id = ?`,
		strings.TrimSpace(receiptID), strings.TrimSpace(receiptID), owner.SessionID, scope, occ)
	return err
}
