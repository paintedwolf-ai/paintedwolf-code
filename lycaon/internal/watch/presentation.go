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
			Kind:          questionledgers.ClaimantHostPlan,
			ID:            "watch_delivery",
			ReceiptID:     receiptID,
			AllowRecovery: true,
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
		if err := questionledgers.MarkPresentedTx(ctx, tx, res.ArbitrationID, res.Owner(), receiptID); err != nil {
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

// MarkPresentationAdmittedOccurrences marks ONLY the exact delivered occurrence
// set presented for owner with receiptID, fenced by each row's exact owner and
// generation. Never uses prefix or LIKE matching.
func MarkPresentationAdmittedOccurrences(ctx context.Context, s *Store, owner Owner, occurrenceIDs []string, receiptID string) error {
	return markPresentationAdmittedOccurrences(ctx, s, owner, occurrenceIDs, receiptID, "", "")
}

func markPresentationAdmittedOccurrences(
	ctx context.Context,
	s *Store,
	owner Owner,
	occurrenceIDs []string,
	receiptID string,
	expectedKind questionledgers.ClaimantKind,
	expectedID string,
) error {
	if !s.Configured() || len(occurrenceIDs) == 0 {
		return nil
	}
	owner = owner.Normalized()
	if owner.SessionID == "" {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	for _, rawOcc := range occurrenceIDs {
		occID := strings.TrimSpace(rawOcc)
		if occID == "" {
			continue
		}
		occKey, err := presentationOccurrence(owner, occID).Key()
		if err != nil {
			return err
		}
		var arbID, kind, claimID string
		var gen int64
		err = tx.QueryRowContext(ctx, `
			SELECT arbitration_id, claimant_kind, claimant_id, claim_generation
			FROM presentation_arbitrations
			WHERE occurrence_key = ?
			  AND destination_session_id = ?
			  AND state = 'reserved'`,
			occKey, owner.SessionID,
		).Scan(&arbID, &kind, &claimID, &gen)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		if expectedKind != "" && (questionledgers.ClaimantKind(kind) != expectedKind || claimID != expectedID) {
			continue
		}
		presOwner := questionledgers.PresentationOwner{
			Kind:       questionledgers.ClaimantKind(kind),
			ID:         claimID,
			Generation: gen,
		}
		if err := questionledgers.MarkPresentedTx(ctx, tx, arbID, presOwner, receiptID); err != nil {
			if errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged) {
				continue
			}
			return err
		}
	}
	return tx.Commit()
}

// MarkPresentationAdmittedByHandle marks ONLY the exact delivered fallback-kick
// occurrence for handle presented with receiptID. If handle already carries the
// full process_done:<handle>[:<generation>] occurrence identity it is matched
// verbatim; otherwise it matches ONLY the exact "process_done:<handle>"
// occurrence (never a prefix or LIKE wildcard across generations or handles).
func MarkPresentationAdmittedByHandle(ctx context.Context, s *Store, sessionID, handle, receiptID string) error {
	if !s.Configured() || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(handle) == "" {
		return nil
	}
	occID := strings.TrimSpace(handle)
	if !strings.HasPrefix(occID, "process_done:") {
		occID = "process_done:" + occID
	}
	return markPresentationAdmittedOccurrences(
		ctx, s, SessionOwner(sessionID), []string{occID}, receiptID,
		questionledgers.ClaimantAmbientPending, string(ClaimFallbackKick),
	)
}

// MarkPresentationAdmitted marks a reserved presentation arbitration presented
// with its receipt ID, fenced by its exact occurrence identity and owner.
func MarkPresentationAdmitted(ctx context.Context, s *Store, owner Owner, occurrenceID, receiptID string) error {
	return MarkPresentationAdmittedOccurrences(ctx, s, owner, []string{occurrenceID}, receiptID)
}
