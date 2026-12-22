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

// PresentationRecoveryOwner is the production owner that reconciles durable
// admitted presentations and redelivers abandoned unadmitted reservations
// across restarts with fenced ownership, surfacing all recovery failures.
type PresentationRecoveryOwner struct {
	Database *db.Store
	Guidance *guidancedelivery.Service
	Scans    *coordinatorcontrol.Scans
	OnError  func(error)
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

// redispatchUnadmitted fences an abandoned unadmitted reservation by bumping
// claim_generation and redelivers directly through the real admission owner
// without requiring an in-memory waiter or fresh producer callback.
func (o *PresentationRecoveryOwner) redispatchUnadmitted(ctx context.Context, p questionledgers.PendingPresentation) error {
	if o.Guidance == nil || o.Database == nil {
		return nil
	}
	occTaskID := strings.TrimPrefix(p.OccurrenceKey, "task:")
	var (
		informID anchor.ID
		env      anchor.Envelope
	)
	switch {
	case strings.HasPrefix(occTaskID, "scan_done:"):
		scanID := strings.TrimPrefix(occTaskID, "scan_done:")
		informID = anchor.ScanFinished
		env = anchor.Envelope{Subject: scanID, ScanID: scanID}
		var status string
		var findings int
		if err := o.Database.QueryRowContext(ctx,
			`SELECT status, findings_count FROM code_scans WHERE id = ?`, scanID,
		).Scan(&status, &findings); err == nil {
			env.ScanStatus = status
			env.ScanFindingsCount = findings
		}
	case strings.HasPrefix(occTaskID, "worker_terminal:"):
		jobID := strings.TrimPrefix(occTaskID, "worker_terminal:")
		informID = anchor.WorkerTaskFinished
		env = anchor.Envelope{Subject: jobID}
	case strings.HasPrefix(occTaskID, "worker_leg:"):
		jobID := strings.TrimPrefix(occTaskID, "worker_leg:")
		informID = anchor.LegFinished
		subject := jobID
		var legID string
		if err := o.Database.QueryRowContext(ctx,
			`SELECT COALESCE(leg_id, '') FROM worker_jobs WHERE id = ?`, jobID,
		).Scan(&legID); err == nil && strings.TrimSpace(legID) != "" {
			subject = strings.TrimSpace(legID)
		}
		env = anchor.Envelope{Subject: subject, Vars: map[string]any{"leg_id": subject}}
	default:
		return nil
	}

	tx, err := o.Database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin fenced redispatch tx for %s: %w", p.OccurrenceKey, err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := questionledgers.ArbitratePresentation(
		ctx, tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occTaskID},
		p.DestinationSessionID,
		questionledgers.Claimant{
			Kind:          p.ClaimantKind,
			ID:            p.ClaimantID,
			ReceiptID:     p.ReceiptID,
			AllowRecovery: true,
		},
	)
	if err != nil {
		return fmt.Errorf("fenced redispatch arbitrate for %s: %w", p.OccurrenceKey, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit fenced redispatch for %s: %w", p.OccurrenceKey, err)
	}
	if !res.Granted {
		return nil
	}
	owner := res.Owner()
	env.PresentationClaim = &kick.PresentationClaim{
		ArbitrationID:   res.ArbitrationID,
		OccurrenceKey:   p.OccurrenceKey,
		ClaimantKind:    string(owner.Kind),
		ClaimantID:      owner.ID,
		ClaimGeneration: owner.Generation,
	}
	o.Guidance.Emit(ctx, p.DestinationSessionID, informID, env)
	if err := o.Guidance.DeliverPending(ctx, p.DestinationSessionID); err != nil {
		return fmt.Errorf("deliver redispatched presentation %s: %w", p.OccurrenceKey, err)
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
