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

// PresentationDecision describes how one producer occurrence may be presented to a destination.
type PresentationDecision struct {
	Granted           bool
	TransferredKick   bool
	AlreadyAdmitted   bool
	ExistingClaimKind PresentationKind
	ExistingReceiptID string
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
	default:
		// ClaimWatchEvidence and ClaimCollectedFrame share one host watch-delivery
		// claimant identity so queued watch claims promote in place on collection.
		return questionledgers.Claimant{
			Kind:      questionledgers.ClaimantHostPlan,
			ID:        "watch_delivery",
			ReceiptID: receiptID,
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
		return ClaimWatchEvidence
	default:
		return PresentationKind(claimantID)
	}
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
	if admitted {
		if err := questionledgers.MarkPresentedTx(ctx, tx, res.ArbitrationID, receiptID); err != nil {
			return PresentationDecision{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return PresentationDecision{}, err
	}
	return PresentationDecision{
		Granted:         true,
		TransferredKick: res.SuppressedAmbient,
	}, nil
}

// MarkPresentationAdmittedByHandle marks any reserved fallback kick for handle
// presented with receiptID via single-acknowledgment MarkPresentedTx.
func MarkPresentationAdmittedByHandle(ctx context.Context, s *Store, sessionID, handle, receiptID string) error {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(handle) == "" {
		return nil
	}
	prefix := "task:process_done:" + strings.TrimSpace(handle)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT arbitration_id
		FROM presentation_arbitrations
		WHERE destination_session_id = ?
		  AND claimant_kind = 'ambient_pending'
		  AND state = 'reserved'
		  AND (occurrence_key = ? OR occurrence_key LIKE ?)`,
		strings.TrimSpace(sessionID), prefix, prefix+":%",
	)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if err := questionledgers.MarkPresentedTx(ctx, tx, id, receiptID); err != nil && !errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged) {
			return err
		}
	}
	return tx.Commit()
}

// MarkPresentationAdmitted marks a reserved presentation arbitration presented
// with its receipt ID.
func MarkPresentationAdmitted(ctx context.Context, s *Store, owner Owner, occurrenceID, receiptID string) error {
	if !s.Configured() {
		return nil
	}
	owner = owner.Normalized()
	occurrenceID = strings.TrimSpace(occurrenceID)
	if owner.SessionID == "" || occurrenceID == "" {
		return nil
	}
	occKey, err := presentationOccurrence(owner, occurrenceID).Key()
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
		WHERE occurrence_key = ? AND destination_session_id = ?`,
		occKey, owner.SessionID,
	).Scan(&arbID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := questionledgers.MarkPresentedTx(ctx, tx, arbID, receiptID); err != nil {
		if errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged) {
			return nil
		}
		return err
	}
	return tx.Commit()
}
