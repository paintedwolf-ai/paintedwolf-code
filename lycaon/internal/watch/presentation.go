package watch

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/questionledgers"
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
	return Owner{SessionID: sessionID}.Normalized()
}

// JobOwner returns the worker-job watch owner for sessionID and workerJobID.
func JobOwner(sessionID, workerJobID string) Owner {
	return Owner{SessionID: sessionID, WorkerJobID: workerJobID}.Normalized()
}

// PresentationClaim carries the exact fenced arbitration ownership returned at
// reservation time through delivery and into MarkPresentedTx.
type PresentationClaim struct {
	ArbitrationID string                            `json:"arbitration_id"`
	OccurrenceID  string                            `json:"occurrence_id"`
	Owner         questionledgers.PresentationOwner `json:"owner"`
}

// PresentationDecision describes how one producer occurrence may be presented to a destination.
type PresentationDecision struct {
	Granted           bool
	TransferredKick   bool
	AlreadyAdmitted   bool
	ExistingClaimKind PresentationKind
	ExistingReceiptID string
	Claim             PresentationClaim
}

func presentationOccurrence(owner Owner, occurrenceID string) questionledgers.OccurrenceIdentity {
	taskID := strings.TrimSpace(occurrenceID)
	if owner.WorkerJobID != "" {
		taskID = "job:" + owner.WorkerJobID + ":" + taskID
	}
	return questionledgers.OccurrenceIdentity{Kind: "task", TaskID: taskID}
}

func presentationClaimant(kind PresentationKind, receiptID string) questionledgers.Claimant {
	switch kind {
	case ClaimFallbackKick:
		return questionledgers.Claimant{
			Kind:      questionledgers.ClaimantAmbientPending,
			ID:        string(ClaimFallbackKick),
			ReceiptID: receiptID,
		}
	case ClaimDirectWait:
		return questionledgers.Claimant{
			Kind:      questionledgers.ClaimantHostPlan,
			ID:        string(ClaimDirectWait),
			ReceiptID: receiptID,
		}
	case ClaimCollectedFrame:
		rcpt := strings.TrimSpace(receiptID)
		claimID := "watch_delivery"
		if rcpt != "" {
			claimID = "watch_delivery:" + rcpt
		}
		return questionledgers.Claimant{
			Kind:      questionledgers.ClaimantHostPlan,
			ID:        claimID,
			ReceiptID: rcpt,
		}
	default:
		// ClaimWatchEvidence reserves the occurrence for watch delivery without
		// granting open-ended recovery to subsequent collectors.
		return questionledgers.Claimant{
			Kind:      questionledgers.ClaimantHostPlan,
			ID:        string(ClaimWatchEvidence),
			ReceiptID: strings.TrimSpace(receiptID),
		}
	}
}

func presentationKindFromArbiter(kind questionledgers.ClaimantKind, claimantID string) PresentationKind {
	switch kind {
	case questionledgers.ClaimantAmbientPending:
		return ClaimFallbackKick
	case questionledgers.ClaimantHostPlan:
		if claimantID == string(ClaimDirectWait) {
			return ClaimDirectWait
		}
		if strings.HasPrefix(claimantID, "watch_delivery:") || claimantID == "watch_delivery" {
			return ClaimCollectedFrame
		}
		return ClaimWatchEvidence
	default:
		return PresentationKind(claimantID)
	}
}

func claimPresentationTx(
	ctx context.Context,
	tx *sql.Tx,
	owner Owner,
	occurrenceID string,
	kind PresentationKind,
	admitted bool,
	receiptID string,
) (PresentationDecision, error) {
	owner = owner.Normalized()
	occurrenceID = strings.TrimSpace(occurrenceID)
	if owner.SessionID == "" || occurrenceID == "" {
		return PresentationDecision{Granted: true}, nil
	}
	occ := presentationOccurrence(owner, occurrenceID)
	claimant := presentationClaimant(kind, receiptID)
	res, err := questionledgers.ArbitratePresentation(ctx, tx, occ, owner.SessionID, claimant)
	if err != nil {
		return PresentationDecision{}, err
	}
	if !res.Granted {
		return PresentationDecision{
			Granted:           false,
			AlreadyAdmitted:   res.State == questionledgers.PresentationPresented,
			ExistingClaimKind: presentationKindFromArbiter(res.ExistingClaimant, res.ExistingClaimID),
			ExistingReceiptID: res.ExistingReceiptID,
		}, nil
	}
	claim := PresentationClaim{
		ArbitrationID: res.ArbitrationID,
		OccurrenceID:  occurrenceID,
		Owner:         res.Owner(),
	}
	if admitted {
		if err := questionledgers.MarkPresentedTx(ctx, tx, claim.ArbitrationID, claim.Owner, receiptID); err != nil {
			return PresentationDecision{}, err
		}
	}
	return PresentationDecision{
		Granted:         true,
		TransferredKick: res.SuppressedAmbient,
		Claim:           claim,
	}, nil
}

// ClaimPresentation records or transfers a single presentation claim per
// destination and producer occurrence through questionledgers.ArbitratePresentation.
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

	dec, err := claimPresentationTx(ctx, tx, owner, occurrenceID, kind, admitted, receiptID)
	if err != nil {
		return PresentationDecision{}, err
	}
	if err := tx.Commit(); err != nil {
		return PresentationDecision{}, err
	}
	return dec, nil
}

func markPresentationAdmittedClaimsTx(ctx context.Context, tx *sql.Tx, claims []PresentationClaim, receiptID string) error {
	for _, claim := range claims {
		if strings.TrimSpace(claim.ArbitrationID) == "" {
			continue
		}
		if err := questionledgers.MarkPresentedTx(ctx, tx, claim.ArbitrationID, claim.Owner, receiptID); err != nil {
			return err
		}
	}
	return nil
}

// MarkPresentationAdmittedClaims acknowledges each claim using the exact fenced
// owner and generation returned at reservation time. It never reads the current
// claimant/generation from storage to forge caller credentials.
func MarkPresentationAdmittedClaims(ctx context.Context, s *Store, claims []PresentationClaim, receiptID string) error {
	if !s.Configured() || len(claims) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := markPresentationAdmittedClaimsTx(ctx, tx, claims, receiptID); err != nil {
		return err
	}
	return tx.Commit()
}

// MarkPresentationAdmitted acknowledges a single reserved presentation claim
// using the exact owner and generation returned by ClaimPresentation.
func MarkPresentationAdmitted(ctx context.Context, s *Store, claim PresentationClaim, receiptID string) error {
	return MarkPresentationAdmittedClaims(ctx, s, []PresentationClaim{claim}, receiptID)
}

// MarkPresentationAdmittedByHandle marks ONLY the exact delivered fallback-kick
// occurrence for handle presented with receiptID, fenced strictly to the initial
// fallback_kick owner (ClaimantAmbientPending, "fallback_kick", generation 1).
// If ownership transferred to a host plan or bumped generation, acknowledgment
// is rejected without touching the replacement reservation.
func MarkPresentationAdmittedByHandle(ctx context.Context, s *Store, sessionID, handle, receiptID string) error {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(handle) == "" {
		return nil
	}
	occID := strings.TrimSpace(handle)
	if !strings.HasPrefix(occID, "process_done:") {
		occID = "process_done:" + occID
	}
	owner := SessionOwner(sessionID)
	occKey, err := presentationOccurrence(owner, occID).Key()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var arbID string
	err = tx.QueryRowContext(ctx, `
		SELECT arbitration_id
		FROM presentation_arbitrations
		WHERE occurrence_key = ?
		  AND destination_session_id = ?`,
		occKey, owner.SessionID,
	).Scan(&arbID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	fallbackOwner := questionledgers.PresentationOwner{
		Kind:       questionledgers.ClaimantAmbientPending,
		ID:         string(ClaimFallbackKick),
		Generation: 1,
	}
	if err := questionledgers.MarkPresentedTx(ctx, tx, arbID, fallbackOwner, receiptID); err != nil {
		if errors.Is(err, questionledgers.ErrPresentationOwnershipLost) || errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged) {
			return nil
		}
		return err
	}
	return tx.Commit()
}
