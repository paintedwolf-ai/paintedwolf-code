package questionledgers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// ErrAgentPrimaryClaimRefused is returned when an agent watch or wait attempts
// to claim primary presentation. Only host claimants may hold primary
// presentation; agent watches record reference matches instead.
var ErrAgentPrimaryClaimRefused = errors.New("agent watches cannot claim primary presentation")

// ErrPresentationAlreadyAcknowledged is returned when MarkPresentedTx is called
// for an arbitration that has already been acknowledged as presented.
var ErrPresentationAlreadyAcknowledged = errors.New("presentation arbitration already acknowledged")

// ErrArbitrationNotFound is returned when MarkPresentedTx cannot find the
// requested arbitration_id.
var ErrArbitrationNotFound = errors.New("presentation arbitration not found")

// PresentationState names the four distinct lifecycle states tracked by the
// presentation arbiter.
type PresentationState string

const (
	PresentationObserved  PresentationState = "observed"
	PresentationMatched   PresentationState = "matched"
	PresentationReserved  PresentationState = "reserved"
	PresentationPresented PresentationState = "presented"
)

// ClaimantKind identifies who is attempting to claim primary presentation.
type ClaimantKind string

const (
	ClaimantAmbientPending ClaimantKind = "ambient_pending"
	ClaimantAmbient        ClaimantKind = "ambient"
	ClaimantHostPlan       ClaimantKind = "host_plan"
	ClaimantAgentWatch     ClaimantKind = "agent_watch"
)

// OccurrenceIdentity uniquely identifies one presentable occurrence.
type OccurrenceIdentity struct {
	Kind      string // "event_global", "event", "task", "output"
	Source    string
	Scope     string
	Epoch     string
	Seq       int64
	GlobalSeq int64
	TaskID    string
}

// EventOccurrence constructs the stable private occurrence identity for a
// ledgered event_log row using its internal global_seq. Reservations,
// retention, and delivery key on this identity so visibility basis changes
// never invalidate reservations or orphan pins.
func EventOccurrence(globalSeq int64) OccurrenceIdentity {
	return OccurrenceIdentity{Kind: "event_global", GlobalSeq: globalSeq}
}

// Key returns the canonical persistence key for this occurrence.
func (o OccurrenceIdentity) Key() (string, error) {
	switch strings.TrimSpace(o.Kind) {
	case "event_global":
		if o.GlobalSeq <= 0 {
			return "", errors.New("event_global occurrence requires positive global_seq")
		}
		return fmt.Sprintf("event:event_log:%d", o.GlobalSeq), nil
	case "event":
		if strings.TrimSpace(o.Source) == "" || strings.TrimSpace(o.Scope) == "" || strings.TrimSpace(o.Epoch) == "" || o.Seq <= 0 {
			return "", errors.New("event occurrence requires source, scope, epoch, and positive seq")
		}
		return fmt.Sprintf("event:%s:%s:%s:%d", strings.TrimSpace(o.Source), strings.TrimSpace(o.Scope), strings.TrimSpace(o.Epoch), o.Seq), nil
	case "task":
		if strings.TrimSpace(o.TaskID) == "" {
			return "", errors.New("task occurrence requires task_id")
		}
		return "task:" + strings.TrimSpace(o.TaskID), nil
	case "output":
		if strings.TrimSpace(o.TaskID) == "" || o.Seq <= 0 {
			return "", errors.New("output occurrence requires task_id and positive seq")
		}
		return fmt.Sprintf("output:%s:%d", strings.TrimSpace(o.TaskID), o.Seq), nil
	default:
		return "", fmt.Errorf("unknown occurrence kind %q", o.Kind)
	}
}

// Claimant names the claimant attempting primary presentation.
type Claimant struct {
	Kind      ClaimantKind
	ID        string
	ReceiptID string
}

// ArbitrationResult describes the outcome of ArbitratePresentation.
type ArbitrationResult struct {
	ArbitrationID     string
	Granted           bool
	Recovered         bool
	State             PresentationState
	ExistingClaimant  ClaimantKind
	ExistingClaimID   string
	ExistingReceiptID string
	SuppressedAmbient bool
}

// ArbitratePresentation decides primary presentation inside tx for one
// (occurrence, destination) pair. Only host claimants (ambient_pending,
// ambient, host_plan) may hold primary presentation; agent watches are refused
// with ErrAgentPrimaryClaimRefused.
func ArbitratePresentation(ctx context.Context, tx *sql.Tx, occurrence OccurrenceIdentity, destinationSessionID string, claimant Claimant) (ArbitrationResult, error) {
	if tx == nil {
		return ArbitrationResult{}, errors.New("questionledgers: transaction required")
	}
	if claimant.Kind == ClaimantAgentWatch {
		return ArbitrationResult{}, ErrAgentPrimaryClaimRefused
	}
	if claimant.Kind != ClaimantAmbientPending && claimant.Kind != ClaimantAmbient && claimant.Kind != ClaimantHostPlan {
		return ArbitrationResult{}, fmt.Errorf("questionledgers: unsupported claimant kind %q", claimant.Kind)
	}
	occKey, err := occurrence.Key()
	if err != nil {
		return ArbitrationResult{}, err
	}
	dest := strings.TrimSpace(destinationSessionID)
	if dest == "" {
		return ArbitrationResult{}, errors.New("questionledgers: destination session required")
	}
	now := timelayout.Format(time.Now().UTC())

	var existingID, existingState, existingKind, existingClaimantID, existingReceipt string
	err = tx.QueryRowContext(ctx, `
		SELECT arbitration_id, state, claimant_kind, claimant_id, receipt_id
		FROM presentation_arbitrations
		WHERE occurrence_key = ? AND destination_session_id = ?`,
		occKey, dest,
	).Scan(&existingID, &existingState, &existingKind, &existingClaimantID, &existingReceipt)

	if errors.Is(err, sql.ErrNoRows) {
		arbID := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO presentation_arbitrations (
				arbitration_id, occurrence_key, destination_session_id,
				state, claimant_kind, claimant_id, receipt_id, suppressed_by,
				created_at, updated_at
			) VALUES (?, ?, ?, 'reserved', ?, ?, ?, '', ?, ?)`,
			arbID, occKey, dest, string(claimant.Kind), strings.TrimSpace(claimant.ID),
			strings.TrimSpace(claimant.ReceiptID), now, now,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("insert presentation_arbitrations: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID: arbID,
			Granted:       true,
			State:         PresentationReserved,
		}, nil
	}
	if err != nil {
		return ArbitrationResult{}, fmt.Errorf("query presentation_arbitrations: %w", err)
	}

	// Already presented: never re-present to this destination.
	if PresentationState(existingState) == PresentationPresented {
		return ArbitrationResult{
			ArbitrationID:     existingID,
			Granted:           false,
			State:             PresentationPresented,
			ExistingClaimant:  ClaimantKind(existingKind),
			ExistingClaimID:   existingClaimantID,
			ExistingReceiptID: existingReceipt,
		}, nil
	}

	// An ambient_pending reservation converts to a matching host plan (suppressing
	// ambient with a receipt naming the plan) or falls back to ambient.
	if ClaimantKind(existingKind) == ClaimantAmbientPending && (claimant.Kind == ClaimantHostPlan || claimant.Kind == ClaimantAmbient) {
		suppressedBy := ""
		if claimant.Kind == ClaimantHostPlan {
			suppressedBy = strings.TrimSpace(claimant.ID)
		}
		nextReceipt := strings.TrimSpace(claimant.ReceiptID)
		if nextReceipt == "" {
			nextReceipt = existingReceipt
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE presentation_arbitrations
			SET claimant_kind = ?, claimant_id = ?, receipt_id = ?, suppressed_by = ?, updated_at = ?
			WHERE arbitration_id = ?`,
			string(claimant.Kind), strings.TrimSpace(claimant.ID), nextReceipt, suppressedBy, now, existingID,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("convert ambient_pending reservation: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID:     existingID,
			Granted:           true,
			State:             PresentationReserved,
			SuppressedAmbient: claimant.Kind == ClaimantHostPlan,
		}, nil
	}

	// Guarded same-claimant crash recovery: a reserved arbitration whose
	// claimant retries with the exact same non-empty (claimant_kind, claimant_id)
	// before MarkPresentedTx committed may recover its reservation.
	claimantID := strings.TrimSpace(claimant.ID)
	if PresentationState(existingState) == PresentationReserved &&
		ClaimantKind(existingKind) == claimant.Kind &&
		claimantID != "" && existingClaimantID == claimantID {
		nextReceipt := strings.TrimSpace(claimant.ReceiptID)
		if nextReceipt == "" {
			nextReceipt = existingReceipt
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE presentation_arbitrations
			SET receipt_id = ?, updated_at = ?
			WHERE arbitration_id = ? AND state = 'reserved'`,
			nextReceipt, now, existingID,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("recover same-claimant reservation: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID:     existingID,
			Granted:           true,
			Recovered:         true,
			State:             PresentationReserved,
			ExistingClaimant:  ClaimantKind(existingKind),
			ExistingClaimID:   existingClaimantID,
			ExistingReceiptID: nextReceipt,
		}, nil
	}

	return ArbitrationResult{
		ArbitrationID:     existingID,
		Granted:           false,
		State:             PresentationState(existingState),
		ExistingClaimant:  ClaimantKind(existingKind),
		ExistingClaimID:   existingClaimantID,
		ExistingReceiptID: existingReceipt,
	}, nil
}

// MarkPresentedTx transitions a reserved presentation arbitration to presented
// inside tx. It enforces single acknowledgment: a second call for an already
// presented arbitration returns ErrPresentationAlreadyAcknowledged without
// modifying the stored receipt.
func MarkPresentedTx(ctx context.Context, tx *sql.Tx, arbitrationID, receiptID string) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	arbID := strings.TrimSpace(arbitrationID)
	if arbID == "" {
		return ErrArbitrationNotFound
	}
	now := timelayout.Format(time.Now().UTC())
	rcpt := strings.TrimSpace(receiptID)
	res, err := tx.ExecContext(ctx, `
		UPDATE presentation_arbitrations
		SET state = 'presented',
		    receipt_id = CASE WHEN ? != '' THEN ? ELSE receipt_id END,
		    updated_at = ?
		WHERE arbitration_id = ? AND state = 'reserved'`,
		rcpt, rcpt, now, arbID,
	)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 1 {
		return nil
	}
	var currentState string
	err = tx.QueryRowContext(ctx,
		`SELECT state FROM presentation_arbitrations WHERE arbitration_id = ?`,
		arbID,
	).Scan(&currentState)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrArbitrationNotFound
	}
	if err != nil {
		return err
	}
	if PresentationState(currentState) == PresentationPresented {
		return ErrPresentationAlreadyAcknowledged
	}
	return fmt.Errorf("questionledgers: arbitration %s in non-reserved state %q", arbID, currentState)
}

// ReferenceMatchInput records an agent watch's reference match without claiming
// primary presentation.
type ReferenceMatchInput struct {
	Occurrence           OccurrenceIdentity
	DestinationSessionID string
	WatchID              string
	PresentationID       string
	ProjectedRowsJSON    string
	CausalAncestry       []string
}

// RecordReferenceMatchTx records an agent watch's reference match for an
// occurrence and destination without affecting primary presentation.
func RecordReferenceMatchTx(ctx context.Context, tx *sql.Tx, in ReferenceMatchInput) (string, error) {
	if tx == nil {
		return "", errors.New("questionledgers: transaction required")
	}
	occKey, err := in.Occurrence.Key()
	if err != nil {
		return "", err
	}
	dest := strings.TrimSpace(in.DestinationSessionID)
	watchID := strings.TrimSpace(in.WatchID)
	if dest == "" || watchID == "" {
		return "", errors.New("questionledgers: destination and watch_id required")
	}
	rowsJSON := strings.TrimSpace(in.ProjectedRowsJSON)
	if rowsJSON == "" {
		rowsJSON = "[]"
	}
	ancestryRaw, err := json.Marshal(nonNilStrings(in.CausalAncestry))
	if err != nil {
		return "", fmt.Errorf("encode causal ancestry: %w", err)
	}
	matchID := uuid.NewString()
	now := timelayout.Format(time.Now().UTC())
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO presentation_reference_matches (
			match_id, occurrence_key, destination_session_id, watch_id,
			presentation_id, projected_rows_json, causal_ancestry_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(occurrence_key, destination_session_id, watch_id) DO NOTHING`,
		matchID, occKey, dest, watchID, strings.TrimSpace(in.PresentationID),
		rowsJSON, string(ancestryRaw), now,
	); err != nil {
		return "", fmt.Errorf("insert presentation_reference_matches: %w", err)
	}
	var storedID string
	if err := tx.QueryRowContext(ctx, `
		SELECT match_id FROM presentation_reference_matches
		WHERE occurrence_key = ? AND destination_session_id = ? AND watch_id = ?`,
		occKey, dest, watchID,
	).Scan(&storedID); err != nil {
		return "", err
	}
	return storedID, nil
}
