package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/watch"
)

// lookupDurableDestinationAdmission queries destination-and-occurrence-keyed
// durable admission evidence (presentation_admissions and committed
// watch_deliveries/watch_matches). It never accepts a job-only row without
// matching destination and occurrence kind.
func lookupDurableDestinationAdmission(ctx context.Context, database *db.Store, sessionID, occTaskID string) (string, bool, error) {
	if database == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(occTaskID) == "" {
		return "", false, nil
	}
	sessionID = strings.TrimSpace(sessionID)
	occTaskID = strings.TrimSpace(occTaskID)
	occKey := "task:" + occTaskID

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
		jobID = strings.TrimSpace(jobID)
		if jobID == "" {
			return "", false, nil
		}
		occTaskID := "worker_terminal:" + jobID
		if isLeg {
			occTaskID = "worker_leg:" + jobID
		}
		return lookupDurableDestinationAdmission(ctx, database, parentSessionID, occTaskID)
	}
}

// durableScanAdmissionLookup checks destination-and-occurrence-keyed durable
// evidence for scan_done:<scanID>.
func durableScanAdmissionLookup(database *db.Store) func(ctx context.Context, sessionID, scanID string) (string, bool, error) {
	return func(ctx context.Context, sessionID, scanID string) (string, bool, error) {
		scanID = strings.TrimSpace(scanID)
		if scanID == "" {
			return "", false, nil
		}
		return lookupDurableDestinationAdmission(ctx, database, sessionID, "scan_done:"+scanID)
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
		occTaskID := strings.TrimPrefix(p.OccurrenceKey, "task:")
		if occTaskID == p.OccurrenceKey {
			continue
		}
		durableReceipt, admitted, err := lookupDurableDestinationAdmission(ctx, database, p.DestinationSessionID, occTaskID)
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
				ctx, tx,
				questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occTaskID},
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

// startPendingScanRetryLoop runs a bounded retry loop for scan completion wakes
// and durable outstanding presentation reconciliations.
func startPendingScanRetryLoop(ctx context.Context, database *db.Store, scans *coordinatorcontrol.Scans) func(context.Context) error {
	if scans == nil && database == nil {
		return func(context.Context) error { return nil }
	}
	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				if scans != nil && scans.PendingRetryCount() > 0 {
					_ = scans.RetryPending(loopCtx)
				}
				if database != nil {
					_ = RecoverPendingPresentations(loopCtx, database, nil)
				}
			}
		}
	}()
	return func(context.Context) error {
		cancel()
		<-done
		return nil
	}
}
