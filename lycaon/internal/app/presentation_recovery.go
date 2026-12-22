package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/session/guidancedelivery"
	"github.com/lycaon/lycaon/internal/watch"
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
func lookupDurableDestinationAdmission(ctx context.Context, database *db.Store, sessionID, occTaskID string) (string, bool, error) {
	if database == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(occTaskID) == "" {
		return "", false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	occTaskID = strings.TrimSpace(occTaskID)
	occKey := "task:" + occTaskID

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
	err := database.QueryRowContext(ctx, `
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
		sessionID, occTaskID,
	).Scan(&deliveryID)
	if err == nil && strings.TrimSpace(deliveryID) != "" {
		return deliveryID, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	return "", false, nil
}

// durableWorkerAdmissionLookup checks destination-and-occurrence-keyed durable
// evidence for worker_terminal:<jobID> or worker_leg:<jobID>.
func durableWorkerAdmissionLookup(database *db.Store) func(ctx context.Context, parentSessionID, jobID string, isLeg bool) (string, bool, error) {
	return func(ctx context.Context, parentSessionID, jobID string, isLeg bool) (string, bool, error) {
		kind := questionledgers.TaskPresentationWorkerTerminal
		if isLeg {
			kind = questionledgers.TaskPresentationWorkerLeg
		}
		occ, _, err := questionledgers.TaskOccurrence(kind, jobID)
		if err != nil {
			return "", false, nil
		}
		return lookupDurableDestinationAdmission(ctx, database, parentSessionID, occ.TaskID)
	}
}

// durableScanAdmissionLookup checks destination-and-occurrence-keyed durable
// evidence for scan_done:<scanID>.
func durableScanAdmissionLookup(database *db.Store) func(ctx context.Context, sessionID, scanID string) (string, bool, error) {
	return func(ctx context.Context, sessionID, scanID string) (string, bool, error) {
		occ, _, err := questionledgers.TaskOccurrence(questionledgers.TaskPresentationScanDone, scanID)
		if err != nil {
			return "", false, nil
		}
		return lookupDurableDestinationAdmission(ctx, database, sessionID, occ.TaskID)
	}
}

// guidanceRecoverDeliver binds recovery delivery to the real guidancedelivery
// admission owner so recovered wakes commit through the same transcript path as
// first delivery.
func guidanceRecoverDeliver(guidance *guidancedelivery.Service) func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) error {
	return func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) error {
		if guidance == nil {
			return errors.New("guidance delivery service unavailable")
		}
		guidance.Emit(ctx, sessionID, inform, env)
		return guidance.DeliverPending(ctx, sessionID)
	}
}

// settleAdmittedKickPresentation records durable host-kick admission (backed by
// a committed transcript message ID) and settles presentation_arbitrations using
// the exact original typed claim carried through kick admission. Persistence
// errors are propagated cleanly rather than discarded.
func settleAdmittedKickPresentation(
	ctx context.Context,
	database *db.Store,
	watchStore *watch.Store,
	sessionID, kickID, subject, receiptID string,
	claim kick.PresentationClaim,
) error {
	subject = strings.TrimSpace(subject)
	receiptID = strings.TrimSpace(receiptID)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || receiptID == "" {
		return nil
	}
	if anchor.SameInform(kickID, anchor.ProcessFinished) && strings.TrimSpace(claim.ArbitrationID) == "" {
		if subject == "" {
			return nil
		}
		return watch.MarkPresentationAdmittedByHandle(ctx, watchStore, sessionID, subject, receiptID)
	}
	if database == nil {
		return nil
	}
	arbID := strings.TrimSpace(claim.ArbitrationID)
	if arbID == "" {
		// Without an explicit carried claim, nothing is guessed from subject alone.
		return nil
	}
	owner := questionledgers.PresentationOwner{
		Kind:       questionledgers.ClaimantKind(strings.TrimSpace(claim.ClaimantKind)),
		ID:         strings.TrimSpace(claim.ClaimantID),
		Generation: claim.ClaimGeneration,
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin kick admission settlement tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := questionledgers.RecordDurableAdmissionTx(
		ctx, tx, claim.OccurrenceKey, sessionID, owner.Kind, owner.ID, receiptID,
	); err != nil {
		return fmt.Errorf("record durable kick admission: %w", err)
	}
	if err := questionledgers.MarkPresentedWithOccurrenceTx(
		ctx, tx, arbID, claim.OccurrenceKey, owner, receiptID,
	); err != nil {
		return fmt.Errorf("settle kick presentation arbitration: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit kick admission settlement: %w", err)
	}
	return nil
}

// RecoverPendingPresentations scans durable reserved presentation_arbitrations
// independently of in-memory queues or waiter maps. Rows with durable
// destination admission evidence are reconciled to presented without another
// delivery; unadmitted rows are handed to redispatch for fenced recovery.
func RecoverPendingPresentations(
	ctx context.Context,
	database *db.Store,
	redispatch func(context.Context, questionledgers.PendingPresentation) error,
) error {
	if database == nil {
		return nil
	}
	rtx, err := database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin list reserved presentations tx: %w", err)
	}
	pending, listErr := questionledgers.ListReservedPresentationsTx(ctx, rtx)
	_ = rtx.Rollback()
	if listErr != nil {
		return fmt.Errorf("list reserved presentations: %w", listErr)
	}

	var errs []error
	for _, p := range pending {
		_, _, occ, ok := questionledgers.ParseTaskOccurrenceKey(p.OccurrenceKey)
		if !ok {
			continue
		}
		durableReceipt, admitted, err := lookupDurableDestinationAdmission(ctx, database, p.DestinationSessionID, occ.TaskID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if admitted {
			tx, err := database.BeginTx(ctx, nil)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			_, confirmErr := questionledgers.ConfirmDurableAdmissionTx(
				ctx, tx, occ,
				p.DestinationSessionID,
				questionledgers.Claimant{Kind: p.ClaimantKind, ID: p.ClaimantID, ReceiptID: p.ReceiptID},
				durableReceipt,
			)
			if confirmErr != nil {
				_ = tx.Rollback()
				errs = append(errs, confirmErr)
				continue
			}
			if err := tx.Commit(); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if redispatch != nil {
			if err := redispatch(ctx, p); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// PresentationRecoverer is implemented by each typed outcome owner (scans,
// worker outcomes) so restart recovery reuses the exact same fact lookup and
// envelope construction as first delivery without a duplicate prefix table.
type PresentationRecoverer interface {
	RecoverPresentation(ctx context.Context, p questionledgers.PendingPresentation) (handled bool, err error)
}

// PresentationRecoveryOwner is the production owner that reconciles durable
// admitted presentations and delegates unadmitted reservations to the same
// typed outcome owners that perform first delivery, surfacing all failures.
type PresentationRecoveryOwner struct {
	Database   *db.Store
	Scans      *coordinatorcontrol.Scans
	Recoverers []PresentationRecoverer
	OnError    func(error)
}

// RecoverOnce runs one recovery pass across pending scan retries and durable
// reserved presentations, returning any failures.
func (o *PresentationRecoveryOwner) RecoverOnce(ctx context.Context) error {
	if o == nil {
		return nil
	}
	var errs []error
	if o.Scans != nil && o.Scans.PendingRetryCount() > 0 {
		if err := o.Scans.RetryPending(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if o.Database != nil {
		if err := RecoverPendingPresentations(ctx, o.Database, o.redispatchUnadmitted); err != nil {
			errs = append(errs, err)
		}
	}
	err := errors.Join(errs...)
	if err != nil {
		slog.Warn("presentation recovery pass failed", "err", err)
		if o.OnError != nil {
			o.OnError(err)
		}
	}
	return err
}

func (o *PresentationRecoveryOwner) redispatchUnadmitted(ctx context.Context, p questionledgers.PendingPresentation) error {
	for _, r := range o.Recoverers {
		if r == nil {
			continue
		}
		handled, err := r.RecoverPresentation(ctx, p)
		if err != nil {
			return err
		}
		if handled {
			return nil
		}
	}
	return nil
}

// Start runs an immediate startup recovery pass followed by a bounded periodic
// loop, surfacing errors via slog and OnError.
func (o *PresentationRecoveryOwner) Start(ctx context.Context) func(context.Context) error {
	if o == nil {
		return func(context.Context) error { return nil }
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = o.RecoverOnce(loopCtx)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				_ = o.RecoverOnce(loopCtx)
			}
		}
	}()
	return func(context.Context) error {
		cancel()
		<-done
		return nil
	}
}
