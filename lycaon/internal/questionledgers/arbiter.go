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

// ErrClaimantIDRequired is returned when ArbitratePresentation receives an
// empty claimant ID. Every host claimant must supply a stable non-empty
// identity so ownership can be fenced through admission and acknowledgment.
var ErrClaimantIDRequired = errors.New("presentation claimant_id required")

// ErrPresentationReceiptMismatch is returned when same-claimant recovery
// attempts to change an already-recorded delivery receipt.
var ErrPresentationReceiptMismatch = errors.New("presentation recovery receipt mismatch")

// ErrPresentationOwnershipLost is returned when MarkPresentedTx is called by a
// stale claimant or stale generation (for example after transfer or recovery).
var ErrPresentationOwnershipLost = errors.New("presentation arbitration ownership lost")

// ErrPresentationAlreadyAcknowledged is returned when MarkPresentedTx is called
// for an arbitration that has already been acknowledged as presented.
var ErrPresentationAlreadyAcknowledged = errors.New("presentation arbitration already acknowledged")

// ErrArbitrationNotFound is returned when MarkPresentedTx cannot find the
// requested arbitration_id.
var ErrArbitrationNotFound = errors.New("presentation arbitration not found")

// ErrPresentationOccurrenceMismatch is returned when an admission receipt
// carries an occurrence_key that does not match the arbitration row.
var ErrPresentationOccurrenceMismatch = errors.New("presentation arbitration occurrence mismatch")

// presentationMessageNamespace is the fixed UUIDv5 namespace used to derive
// deterministic transcript message IDs for presentation-arbitrated host kicks.
var presentationMessageNamespace = uuid.MustParse("8b7a7c84-51a4-4f2d-9f4c-5e9a3d1f0a21")

// DeterministicPresentationMessageID derives the stable transcript message ID
// for one (destination_session_id, occurrence_key) pair so the committed
// messages row itself serves as atomic durable admission evidence at transcript
// commit with zero crash gap before settlement.
func DeterministicPresentationMessageID(destinationSessionID, occurrenceKey string) string {
	dest := strings.TrimSpace(destinationSessionID)
	occ := strings.TrimSpace(occurrenceKey)
	if dest == "" || occ == "" {
		return ""
	}
	return uuid.NewSHA1(presentationMessageNamespace, []byte(dest+"\x00"+occ)).String()
}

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
	// AllowRecovery permits guarded same-claimant recovery of an existing
	// reserved row when the claimant's (Kind, ID) matches and the receipt is
	// unchanged. Live delivery callbacks must leave AllowRecovery false so a
	// concurrent callback cannot regain an in-flight reservation.
	AllowRecovery bool
}

// PresentationOwner fences MarkPresentedTx to the exact claimant and generation
// that won ArbitratePresentation.
type PresentationOwner struct {
	Kind       ClaimantKind `json:"kind"`
	ID         string       `json:"id"`
	Generation int64        `json:"generation"`
}

// ArbitrationResult describes the outcome of ArbitratePresentation.
type ArbitrationResult struct {
	ArbitrationID     string
	Granted           bool
	Recovered         bool
	State             PresentationState
	ClaimantKind      ClaimantKind
	ClaimantID        string
	ClaimGeneration   int64
	ExistingClaimant  ClaimantKind
	ExistingClaimID   string
	ExistingReceiptID string
	SuppressedAmbient bool
}

// Owner returns the fenced PresentationOwner token for a granted arbitration.
func (r ArbitrationResult) Owner() PresentationOwner {
	return PresentationOwner{
		Kind:       r.ClaimantKind,
		ID:         r.ClaimantID,
		Generation: r.ClaimGeneration,
	}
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
	claimantID := strings.TrimSpace(claimant.ID)
	if claimantID == "" {
		return ArbitrationResult{}, ErrClaimantIDRequired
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
	reqReceipt := strings.TrimSpace(claimant.ReceiptID)

	var existingID, existingState, existingKind, existingClaimantID, existingReceipt string
	var existingGen int64
	err = tx.QueryRowContext(ctx, `
		SELECT arbitration_id, state, claimant_kind, claimant_id, claim_generation, receipt_id
		FROM presentation_arbitrations
		WHERE occurrence_key = ? AND destination_session_id = ?`,
		occKey, dest,
	).Scan(&existingID, &existingState, &existingKind, &existingClaimantID, &existingGen, &existingReceipt)

	if errors.Is(err, sql.ErrNoRows) {
		arbID := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO presentation_arbitrations (
				arbitration_id, occurrence_key, destination_session_id,
				state, claimant_kind, claimant_id, claim_generation, receipt_id, suppressed_by,
				created_at, updated_at
			) VALUES (?, ?, ?, 'reserved', ?, ?, 1, ?, '', ?, ?)`,
			arbID, occKey, dest, string(claimant.Kind), claimantID,
			reqReceipt, now, now,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("insert presentation_arbitrations: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID:   arbID,
			Granted:         true,
			State:           PresentationReserved,
			ClaimantKind:    claimant.Kind,
			ClaimantID:      claimantID,
			ClaimGeneration: 1,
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
			ClaimGeneration:   existingGen,
			ExistingClaimant:  ClaimantKind(existingKind),
			ExistingClaimID:   existingClaimantID,
			ExistingReceiptID: existingReceipt,
		}, nil
	}

	// An ambient_pending reservation converts to a matching host plan (suppressing
	// ambient with a receipt naming the plan) or falls back to ambient, bumping
	// claim_generation so the previous holder's acknowledgment is fenced.
	if ClaimantKind(existingKind) == ClaimantAmbientPending && (claimant.Kind == ClaimantHostPlan || claimant.Kind == ClaimantAmbient) {
		suppressedBy := ""
		if claimant.Kind == ClaimantHostPlan {
			suppressedBy = claimantID
		}
		nextReceipt := reqReceipt
		if nextReceipt == "" {
			nextReceipt = existingReceipt
		}
		nextGen := existingGen + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE presentation_arbitrations
			SET claimant_kind = ?, claimant_id = ?, claim_generation = ?, receipt_id = ?, suppressed_by = ?, updated_at = ?
			WHERE arbitration_id = ? AND state = 'reserved' AND claim_generation = ?`,
			string(claimant.Kind), claimantID, nextGen, nextReceipt, suppressedBy, now, existingID, existingGen,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("convert ambient_pending reservation: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID:     existingID,
			Granted:           true,
			State:             PresentationReserved,
			ClaimantKind:      claimant.Kind,
			ClaimantID:        claimantID,
			ClaimGeneration:   nextGen,
			SuppressedAmbient: claimant.Kind == ClaimantHostPlan,
		}, nil
	}

	// A queued watch_evidence placeholder (host_plan, "watch_evidence", empty receipt)
	// promotes once to a concrete collector delivery ("watch_delivery:<deliveryID>"),
	// bumping claim_generation so only that collector's fenced owner may acknowledge.
	// A second simultaneous collector sees the first collector's delivery ID and is denied.
	if PresentationState(existingState) == PresentationReserved &&
		ClaimantKind(existingKind) == ClaimantHostPlan &&
		existingClaimantID == "watch_evidence" &&
		existingReceipt == "" &&
		claimant.Kind == ClaimantHostPlan &&
		strings.HasPrefix(claimantID, "watch_delivery:") {
		nextGen := existingGen + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE presentation_arbitrations
			SET claimant_id = ?, claim_generation = ?, receipt_id = ?, updated_at = ?
			WHERE arbitration_id = ? AND state = 'reserved' AND claim_generation = ?`,
			claimantID, nextGen, reqReceipt, now, existingID, existingGen,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("promote watch_evidence to collector delivery: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID:   existingID,
			Granted:         true,
			State:           PresentationReserved,
			ClaimantKind:    claimant.Kind,
			ClaimantID:      claimantID,
			ClaimGeneration: nextGen,
		}, nil
	}

	// Guarded same-claimant crash recovery: only when explicitly requested with
	// AllowRecovery=true, exact matching (claimant_kind, claimant_id), and an
	// unchanged receipt. Bumps claim_generation to fence any prior live holder.
	if claimant.AllowRecovery &&
		PresentationState(existingState) == PresentationReserved &&
		ClaimantKind(existingKind) == claimant.Kind &&
		existingClaimantID == claimantID {
		if existingReceipt != "" && reqReceipt != "" && reqReceipt != existingReceipt {
			return ArbitrationResult{}, fmt.Errorf("%w: existing=%q requested=%q", ErrPresentationReceiptMismatch, existingReceipt, reqReceipt)
		}
		nextReceipt := existingReceipt
		if nextReceipt == "" {
			nextReceipt = reqReceipt
		}
		nextGen := existingGen + 1
		if _, err := tx.ExecContext(ctx, `
			UPDATE presentation_arbitrations
			SET claim_generation = ?, receipt_id = ?, updated_at = ?
			WHERE arbitration_id = ? AND state = 'reserved' AND claim_generation = ?`,
			nextGen, nextReceipt, now, existingID, existingGen,
		); err != nil {
			return ArbitrationResult{}, fmt.Errorf("recover same-claimant reservation: %w", err)
		}
		return ArbitrationResult{
			ArbitrationID:     existingID,
			Granted:           true,
			Recovered:         true,
			State:             PresentationReserved,
			ClaimantKind:      claimant.Kind,
			ClaimantID:        claimantID,
			ClaimGeneration:   nextGen,
			ExistingClaimant:  ClaimantKind(existingKind),
			ExistingClaimID:   existingClaimantID,
			ExistingReceiptID: nextReceipt,
		}, nil
	}

	return ArbitrationResult{
		ArbitrationID:     existingID,
		Granted:           false,
		State:             PresentationState(existingState),
		ClaimGeneration:   existingGen,
		ExistingClaimant:  ClaimantKind(existingKind),
		ExistingClaimID:   existingClaimantID,
		ExistingReceiptID: existingReceipt,
	}, nil
}

// ReleasePresentationTx hands a reserved arbitration back to replacement (for
// example returning an aborted watch collector batch to watch_evidence) only if
// the caller still holds the exact (claimant_kind, claimant_id, claim_generation).
func ReleasePresentationTx(ctx context.Context, tx *sql.Tx, arbitrationID string, owner PresentationOwner, replacement Claimant) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	arbID := strings.TrimSpace(arbitrationID)
	if arbID == "" {
		return ErrArbitrationNotFound
	}
	ownerID := strings.TrimSpace(owner.ID)
	if ownerID == "" || owner.Generation <= 0 || owner.Kind == "" {
		return ErrPresentationOwnershipLost
	}
	replID := strings.TrimSpace(replacement.ID)
	if replID == "" {
		return ErrClaimantIDRequired
	}
	now := timelayout.Format(time.Now().UTC())
	res, err := tx.ExecContext(ctx, `
		UPDATE presentation_arbitrations
		SET claimant_kind = ?,
		    claimant_id = ?,
		    claim_generation = claim_generation + 1,
		    receipt_id = ?,
		    updated_at = ?
		WHERE arbitration_id = ?
		  AND state = 'reserved'
		  AND claimant_kind = ?
		  AND claimant_id = ?
		  AND claim_generation = ?`,
		string(replacement.Kind), replID, strings.TrimSpace(replacement.ReceiptID), now,
		arbID, string(owner.Kind), ownerID, owner.Generation,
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
	return ErrPresentationOwnershipLost
}

// MarkPresentedWithOccurrenceTx transitions a reserved presentation arbitration
// to presented inside tx only if arbitrationID, expectedOccurrenceKey, and the
// exact fenced (claimant_kind, claimant_id, claim_generation) all match.
func MarkPresentedWithOccurrenceTx(ctx context.Context, tx *sql.Tx, arbitrationID, expectedOccurrenceKey string, owner PresentationOwner, receiptID string) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	arbID := strings.TrimSpace(arbitrationID)
	if arbID == "" {
		return ErrArbitrationNotFound
	}
	wantOcc := strings.TrimSpace(expectedOccurrenceKey)
	if wantOcc != "" {
		var actualOcc string
		err := tx.QueryRowContext(ctx, `SELECT occurrence_key FROM presentation_arbitrations WHERE arbitration_id = ?`, arbID).Scan(&actualOcc)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrArbitrationNotFound
		}
		if err != nil {
			return err
		}
		if actualOcc != wantOcc {
			return fmt.Errorf("%w: arbitration=%q actual=%q receipt_occ=%q", ErrPresentationOccurrenceMismatch, arbID, actualOcc, wantOcc)
		}
	}
	return MarkPresentedTx(ctx, tx, arbID, owner, receiptID)
}

// RecordDurableAdmissionTx persists destination-and-occurrence-keyed proof that
// a wake was durably admitted (for example a committed host-kick transcript
// message ID) so restart recovery can reconcile without re-delivering.
func RecordDurableAdmissionTx(ctx context.Context, tx *sql.Tx, occurrenceKey, destinationSessionID string, claimantKind ClaimantKind, claimantID, receiptID string) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	occKey := strings.TrimSpace(occurrenceKey)
	dest := strings.TrimSpace(destinationSessionID)
	cID := strings.TrimSpace(claimantID)
	rcpt := strings.TrimSpace(receiptID)
	if occKey == "" || dest == "" || claimantKind == "" || cID == "" || rcpt == "" {
		return errors.New("questionledgers: durable admission requires occurrence_key, destination, claimant, and receipt_id")
	}
	now := timelayout.Format(time.Now().UTC())
	_, err := tx.ExecContext(ctx, `
		INSERT INTO presentation_admissions (
			occurrence_key, destination_session_id, claimant_kind, claimant_id, receipt_id, admitted_at
		) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(occurrence_key, destination_session_id) DO NOTHING`,
		occKey, dest, string(claimantKind), cID, rcpt, now,
	)
	return err
}

// LookupDurableAdmissionTx checks whether durable destination admission proof
// exists for the exact (occurrence_key, destination_session_id) pair.
func LookupDurableAdmissionTx(ctx context.Context, tx *sql.Tx, occurrenceKey, destinationSessionID string) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("questionledgers: transaction required")
	}
	var rcpt string
	err := tx.QueryRowContext(ctx, `
		SELECT receipt_id FROM presentation_admissions
		WHERE occurrence_key = ? AND destination_session_id = ?`,
		strings.TrimSpace(occurrenceKey), strings.TrimSpace(destinationSessionID),
	).Scan(&rcpt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return rcpt, strings.TrimSpace(rcpt) != "", nil
}

// PendingPresentation describes an unacknowledged reserved presentation row
// discovered during durable crash recovery.
type PendingPresentation struct {
	ArbitrationID        string
	OccurrenceKey        string
	DestinationSessionID string
	ClaimantKind         ClaimantKind
	ClaimantID           string
	ClaimGeneration      int64
	ReceiptID            string
}

// PresentationQuerier reads outstanding presentations.
type PresentationQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// ListReservedPresentations returns the reserved presentation arbitrations,
// oldest first, in one statement.
func ListReservedPresentations(ctx context.Context, q PresentationQuerier) ([]PendingPresentation, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT arbitration_id, occurrence_key, destination_session_id,
		       claimant_kind, claimant_id, claim_generation, receipt_id
		FROM presentation_arbitrations
		WHERE state = 'reserved'
		ORDER BY created_at ASC, arbitration_id ASC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []PendingPresentation
	for rows.Next() {
		var p PendingPresentation
		var kind string
		if err := rows.Scan(&p.ArbitrationID, &p.OccurrenceKey, &p.DestinationSessionID, &kind, &p.ClaimantID, &p.ClaimGeneration, &p.ReceiptID); err != nil {
			return nil, err
		}
		p.ClaimantKind = ClaimantKind(kind)
		out = append(out, p)
	}
	return out, rows.Err()
}

// MarkPresentedTx transitions a reserved presentation arbitration to presented
// inside tx. It fences ownership on exact (arbitration_id, claimant_kind,
// claimant_id, claim_generation) and enforces single acknowledgment.
func MarkPresentedTx(ctx context.Context, tx *sql.Tx, arbitrationID string, owner PresentationOwner, receiptID string) error {
	if tx == nil {
		return errors.New("questionledgers: transaction required")
	}
	arbID := strings.TrimSpace(arbitrationID)
	if arbID == "" {
		return ErrArbitrationNotFound
	}
	ownerID := strings.TrimSpace(owner.ID)
	if ownerID == "" || owner.Generation <= 0 || owner.Kind == "" {
		return ErrPresentationOwnershipLost
	}
	now := timelayout.Format(time.Now().UTC())
	rcpt := strings.TrimSpace(receiptID)
	res, err := tx.ExecContext(ctx, `
		UPDATE presentation_arbitrations
		SET state = 'presented',
		    receipt_id = CASE WHEN ? != '' THEN ? ELSE receipt_id END,
		    updated_at = ?
		WHERE arbitration_id = ?
		  AND state = 'reserved'
		  AND claimant_kind = ?
		  AND claimant_id = ?
		  AND claim_generation = ?`,
		rcpt, rcpt, now, arbID, string(owner.Kind), ownerID, owner.Generation,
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
	var currentState, currentKind, currentID string
	var currentGen int64
	err = tx.QueryRowContext(ctx, `
		SELECT state, claimant_kind, claimant_id, claim_generation
		FROM presentation_arbitrations WHERE arbitration_id = ?`,
		arbID,
	).Scan(&currentState, &currentKind, &currentID, &currentGen)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrArbitrationNotFound
	}
	if err != nil {
		return err
	}
	if PresentationState(currentState) == PresentationPresented {
		return ErrPresentationAlreadyAcknowledged
	}
	if ClaimantKind(currentKind) != owner.Kind || currentID != ownerID || currentGen != owner.Generation {
		return ErrPresentationOwnershipLost
	}
	return fmt.Errorf("questionledgers: arbitration %s in non-reserved state %q", arbID, currentState)
}

// ConfirmDurableAdmissionTx settles a reserved arbitration from durable
// admission evidence (for example after a crash between admitting a wake and
// running MarkPresentedTx) without re-delivering. Returns (true, nil) when the
// reservation was settled to presented, or (false, nil) if already presented.
func ConfirmDurableAdmissionTx(
	ctx context.Context,
	tx *sql.Tx,
	occurrence OccurrenceIdentity,
	destinationSessionID string,
	claimant Claimant,
	durableReceiptID string,
) (bool, error) {
	if tx == nil {
		return false, errors.New("questionledgers: transaction required")
	}
	durableReceiptID = strings.TrimSpace(durableReceiptID)
	if durableReceiptID == "" {
		return false, errors.New("questionledgers: durable admission receipt required")
	}
	claimant.AllowRecovery = true
	res, err := ArbitratePresentation(ctx, tx, occurrence, destinationSessionID, claimant)
	if err != nil {
		return false, err
	}
	if !res.Granted {
		if res.State == PresentationPresented {
			return false, nil
		}
		return false, ErrPresentationOwnershipLost
	}
	if err := MarkPresentedTx(ctx, tx, res.ArbitrationID, res.Owner(), durableReceiptID); err != nil {
		return false, err
	}
	return true, nil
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
