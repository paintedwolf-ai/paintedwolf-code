package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/workcount"
)

// A pass starts when a claim is released. The backstop only repairs a release
// nobody reported. A pass that could not finish its work is tried again after
// presentationRetryMin, doubling up to the backstop.
const (
	presentationBackstopInterval = 5 * time.Minute
	presentationRetryMin         = 2 * time.Second
)

// lookupDurableDestinationAdmission queries destination-and-occurrence-keyed
// durable admission evidence:
//  1. The committed transcript message itself (keyed deterministically by
//     (destination_session_id, occurrence_key), closing the crash window
//     between transcript commit and observer settlement).
//  2. presentation_admissions (explicit durable admission receipts).
//  3. Committed watch_deliveries / watch_matches.source_occurrence_id.
//
// It never accepts a job-only row without matching destination and kind.
func lookupDurableDestinationAdmission(ctx context.Context, database *db.Store, sessionID string, occ questionledgers.OccurrenceIdentity) (string, bool, error) {
	occKey, err := occ.Key()
	if err != nil {
		return "", false, err
	}
	sessionID = strings.TrimSpace(sessionID)
	if database == nil || sessionID == "" {
		return "", false, nil
	}

	if detMsgID := questionledgers.DeterministicPresentationMessageID(sessionID, occKey); detMsgID != "" {
		var committedMsgID string
		err := database.QueryRowContext(ctx, `
			SELECT id FROM messages
			WHERE id = ? AND session_id = ?`,
			detMsgID, sessionID,
		).Scan(&committedMsgID)
		if err == nil && strings.TrimSpace(committedMsgID) != "" {
			return committedMsgID, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
	}

	var admittedReceipt string
	err = database.QueryRowContext(ctx, `
		SELECT receipt_id FROM presentation_admissions
		WHERE occurrence_key = ? AND destination_session_id = ?`,
		occKey, sessionID,
	).Scan(&admittedReceipt)
	if err == nil && strings.TrimSpace(admittedReceipt) != "" {
		return admittedReceipt, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	var deliveryID string
	err = database.QueryRowContext(ctx, `
		SELECT wm.delivery_id
		FROM watch_matches wm
		JOIN watch_deliveries wd ON wd.delivery_id = wm.delivery_id
		WHERE wd.session_id = ?
		  AND wm.source_occurrence_id = ?
		  AND wd.state = 'committed'
		LIMIT 1`,
		sessionID, occ.TaskID,
	).Scan(&deliveryID)
	if err == nil && strings.TrimSpace(deliveryID) != "" {
		return deliveryID, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	return "", false, nil
}

// newTaskPresenter claims scan and worker presentations against the host store.
func newTaskPresenter(database *db.Store) *questionledgers.TaskPresenter {
	return questionledgers.NewTaskPresenter(database, func(ctx context.Context, sessionID string, occ questionledgers.OccurrenceIdentity) (string, bool, error) {
		return lookupDurableDestinationAdmission(ctx, database, sessionID, occ)
	})
}

// settleAdmittedKickPresentation records durable host-kick admission (backed by
// a committed transcript message ID) and settles presentation_arbitrations using
// the exact original typed claim carried through kick admission. Persistence
// errors are propagated cleanly rather than discarded.
func settleAdmittedKickPresentation(
	ctx context.Context,
	database *db.Store,
	sessionID, receiptID string,
	claim kick.PresentationClaim,
) error {
	receiptID = strings.TrimSpace(receiptID)
	sessionID = strings.TrimSpace(sessionID)
	if database == nil || sessionID == "" || receiptID == "" || strings.TrimSpace(claim.ArbitrationID) == "" {
		return nil
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin kick admission settlement tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := settlePresentationTx(ctx, tx, sessionID, claim, receiptID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit kick admission settlement: %w", err)
	}
	return nil
}

func claimOwner(claim kick.PresentationClaim) questionledgers.PresentationOwner {
	return questionledgers.PresentationOwner{
		Kind:       questionledgers.ClaimantKind(strings.TrimSpace(claim.ClaimantKind)),
		ID:         strings.TrimSpace(claim.ClaimantID),
		Generation: claim.ClaimGeneration,
	}
}

// settlePresentationTx records that the session durably has the claim's
// occurrence under receiptID.
func settlePresentationTx(ctx context.Context, tx *sql.Tx, sessionID string, claim kick.PresentationClaim, receiptID string) error {
	owner := claimOwner(claim)
	if err := questionledgers.RecordDurableAdmissionTx(ctx, tx, claim.OccurrenceKey, sessionID, owner.Kind, owner.ID, receiptID); err != nil {
		return fmt.Errorf("record durable admission: %w", err)
	}
	if err := questionledgers.MarkPresentedWithOccurrenceTx(ctx, tx, claim.ArbitrationID, claim.OccurrenceKey, owner, receiptID); err != nil {
		return fmt.Errorf("settle presentation arbitration: %w", err)
	}
	return nil
}

// presentationClaims is where kicks, wakes and waits return the claims they
// carry.
type presentationClaims struct {
	*questionledgers.TaskPresenter
	kicks *kick.KickEngine
}

// notNeededReceipt marks a claim the session no longer needed delivered.
const notNeededReceipt = "not_needed"

func (c presentationClaims) Retire(sessionID string, claim kick.PresentationClaim) {
	err := c.TaskPresenter.Retire(context.Background(), claim.ArbitrationID, claimOwner(claim), notNeededReceipt)
	switch {
	case err == nil,
		errors.Is(err, questionledgers.ErrArbitrationNotFound),
		errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged),
		errors.Is(err, questionledgers.ErrPresentationOwnershipLost):
	default:
		slog.Warn("presentation not retired", "session_id", sessionID, "occurrence", claim.OccurrenceKey, "err", err)
		c.Release()
	}
}

// SettleTx leaves the caller's record standing when another delivery already
// settled or took over the claim.
func (c presentationClaims) SettleTx(ctx context.Context, tx *sql.Tx, sessionID string, claim kick.PresentationClaim, receiptID string) error {
	err := settlePresentationTx(ctx, tx, sessionID, claim, receiptID)
	if errors.Is(err, questionledgers.ErrPresentationAlreadyAcknowledged) || errors.Is(err, questionledgers.ErrPresentationOwnershipLost) {
		return nil
	}
	return err
}

func (c presentationClaims) DeliveryFailed(sessionID string) { c.kicks.DeliveryFailed(sessionID) }

// bindPresentationClaims makes kicks, wakes and waits account for the claims
// they carry, and returns whether any of them still holds one.
func bindPresentationClaims(presenter *questionledgers.TaskPresenter, kicks *kick.KickEngine, nudges *loopwake.Nudges) func(sessionID, arbitrationID string) bool {
	claims := presentationClaims{TaskPresenter: presenter, kicks: kicks}
	kicks.SetPresentationClaims(claims)
	nudges.SetPresentationClaims(claims)
	return func(sessionID, arbitrationID string) bool {
		return kicks.HoldsPresentation(sessionID, arbitrationID) || nudges.HoldsPresentation(sessionID, arbitrationID)
	}
}

// PresentationRedeliverer is a typed outcome owner (scans, worker outcomes)
// that delivers a reserved presentation again through the wake it uses first.
type PresentationRedeliverer interface {
	RedeliverPresentation(ctx context.Context, p questionledgers.PendingPresentation) (handled bool, err error)
}

// PresentationRedelivery finishes presentations whose delivery ended early:
// it settles those the destination already holds and wakes it for the rest.
type PresentationRedelivery struct {
	Database      *db.Store
	Presentations *questionledgers.TaskPresenter
	Scans         *coordinatorcontrol.Scans
	Redeliverers  []PresentationRedeliverer
	// Held reports a claim that a queued kick or wake still carries.
	Held    func(sessionID, arbitrationID string) bool
	OnError func(error)
}

// Pass delivers what is outstanding and returns any failures. With nothing
// outstanding it runs one statement and reads no rows.
func (o *PresentationRedelivery) Pass(ctx context.Context) error {
	if o == nil {
		return nil
	}
	var errs []error
	if o.Scans != nil && o.Scans.PendingRetryCount() > 0 {
		errs = append(errs, o.Scans.RetryPending(ctx))
	}
	if o.Database != nil {
		pending, err := questionledgers.ListReservedPresentations(ctx, o.Database)
		if err != nil {
			errs = append(errs, fmt.Errorf("list reserved presentations: %w", err))
		}
		for _, p := range pending {
			errs = append(errs, o.redeliver(ctx, p))
		}
	}
	err := errors.Join(errs...)
	if err != nil {
		slog.Warn("presentation redelivery pass failed", "err", err)
		if o.OnError != nil {
			o.OnError(err)
		}
	}
	return err
}

func (o *PresentationRedelivery) redeliver(ctx context.Context, p questionledgers.PendingPresentation) error {
	if _, _, _, ok := questionledgers.ParseTaskOccurrenceKey(p.OccurrenceKey); !ok {
		return nil
	}
	if o.Held != nil && o.Held(p.DestinationSessionID, p.ArbitrationID) {
		return nil
	}
	if settled, err := o.Presentations.SettleAdmitted(ctx, p); err != nil || settled {
		return err
	}
	for _, r := range o.Redeliverers {
		if handled, err := r.RedeliverPresentation(ctx, p); err != nil || handled {
			return err
		}
	}
	return nil
}

// Run makes a pass at boot, then one for each release, and one per backstop
// interval. A pass that failed, or whose claims are released again, is followed
// by another after a growing delay, so work that keeps failing never spins.
func (o *PresentationRedelivery) Run(ctx context.Context) error {
	backstop := time.NewTicker(presentationBackstopInterval)
	defer backstop.Stop()
	tick := workcount.StartPeriodic("app.PresentationRedelivery", presentationBackstopInterval)
	defer tick.Stop()
	tick.DeclareStatements(1)
	ctx = tick.Context(ctx)
	retry := time.NewTimer(presentationBackstopInterval)
	retry.Stop()
	defer retry.Stop()
	spacing := presentationRetryMin
	for {
		retrying := o.Pass(ctx) != nil
		passed := time.Now()
		if retrying {
			retry.Reset(spacing)
		}
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-o.Presentations.Released():
				// One released soon after a pass is likely what that pass
				// delivered, refused again.
				if since := time.Since(passed); retrying || since < spacing {
					if !retrying {
						retrying = true
						retry.Reset(spacing - since)
					}
					continue
				}
				spacing = presentationRetryMin
			case <-retry.C:
				tick.WakeAfter(spacing, presentationBackstopInterval)
				spacing = min(2*spacing, presentationBackstopInterval)
			case <-backstop.C:
				tick.Wake()
			}
			waiting = false
		}
		retry.Stop()
	}
}
