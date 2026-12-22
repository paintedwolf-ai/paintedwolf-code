package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	"github.com/lycaon/lycaon/internal/watch"
)

// durableWorkerAdmissionLookup checks durable destination evidence (committed
// watch delivery or worker_outcome_deliveries) so a crash between admission and
// MarkPresentedTx reconciles without issuing a duplicate parent wake.
func durableWorkerAdmissionLookup(database *db.Store) func(ctx context.Context, parentSessionID, jobID string, isLeg bool) (string, bool, error) {
	return func(ctx context.Context, parentSessionID, jobID string, isLeg bool) (string, bool, error) {
		if database == nil || strings.TrimSpace(parentSessionID) == "" || strings.TrimSpace(jobID) == "" {
			return "", false, nil
		}
		jobID = strings.TrimSpace(jobID)
		parentSessionID = strings.TrimSpace(parentSessionID)
		occID := "worker_terminal:" + jobID
		if isLeg {
			occID = "worker_leg:" + jobID
		}
		var deliveryID string
		err := database.QueryRowContext(ctx, `
			SELECT wm.delivery_id
			FROM watch_matches wm
			JOIN watch_deliveries wd ON wd.delivery_id = wm.delivery_id
			WHERE wd.session_id = ?
			  AND wm.source_occurrence_id = ?
			  AND wd.state = 'committed'
			LIMIT 1`,
			parentSessionID, occID,
		).Scan(&deliveryID)
		if err == nil && strings.TrimSpace(deliveryID) != "" {
			return deliveryID, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		var deliveredAt string
		err = database.QueryRowContext(ctx, `
			SELECT delivered_at FROM worker_outcome_deliveries WHERE worker_job_id = ?`,
			jobID,
		).Scan(&deliveredAt)
		if err == nil && strings.TrimSpace(deliveredAt) != "" {
			if isLeg {
				return "worker_leg_outcome:" + jobID, true, nil
			}
			return "worker_outcome:" + jobID, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		return "", false, nil
	}
}

// durableScanAdmissionLookup checks durable destination evidence (committed
// watch delivery for scan_done:<scanID>) so a crash between admission and
// MarkPresentedTx reconciles without issuing a duplicate scan wake.
func durableScanAdmissionLookup(database *db.Store) func(ctx context.Context, sessionID, scanID string) (string, bool, error) {
	return func(ctx context.Context, sessionID, scanID string) (string, bool, error) {
		if database == nil || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(scanID) == "" {
			return "", false, nil
		}
		occID := "scan_done:" + strings.TrimSpace(scanID)
		var deliveryID string
		err := database.QueryRowContext(ctx, `
			SELECT wm.delivery_id
			FROM watch_matches wm
			JOIN watch_deliveries wd ON wd.delivery_id = wm.delivery_id
			WHERE wd.session_id = ?
			  AND wm.source_occurrence_id = ?
			  AND wd.state = 'committed'
			LIMIT 1`,
			strings.TrimSpace(sessionID), occID,
		).Scan(&deliveryID)
		if err == nil && strings.TrimSpace(deliveryID) != "" {
			return deliveryID, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, err
		}
		return "", false, nil
	}
}

// settleAdmittedKickPresentation records durable host-kick admission (backed by
// a committed transcript message ID) against presentation_arbitrations.
func settleAdmittedKickPresentation(ctx context.Context, database *db.Store, watchStore *watch.Store, sessionID, kickID, subject, receiptID string) {
	subject = strings.TrimSpace(subject)
	receiptID = strings.TrimSpace(receiptID)
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || subject == "" || receiptID == "" {
		return
	}
	if anchor.SameInform(kickID, anchor.ProcessFinished) {
		_ = watch.MarkPresentationAdmittedByHandle(ctx, watchStore, sessionID, subject, receiptID)
		return
	}
	if database == nil {
		return
	}
	var occTaskID, claimID string
	switch {
	case anchor.SameInform(kickID, anchor.WorkerTaskFinished):
		occTaskID = "worker_terminal:" + subject
		claimID = "worker_outcome:" + subject
	case anchor.SameInform(kickID, anchor.LegFinished):
		occTaskID = "worker_leg:" + subject
		claimID = "worker_leg_outcome:" + subject
	case anchor.SameInform(kickID, anchor.ScanFinished):
		occTaskID = "scan_done:" + subject
		claimID = "scan_wait:" + subject
	default:
		return
	}
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, err = questionledgers.ConfirmDurableAdmissionTx(
		ctx, tx,
		questionledgers.OccurrenceIdentity{Kind: "task", TaskID: occTaskID},
		sessionID,
		questionledgers.Claimant{Kind: questionledgers.ClaimantAmbient, ID: claimID, ReceiptID: claimID},
		receiptID,
	)
	if err == nil {
		_ = tx.Commit()
	}
}

// startPendingScanRetryLoop runs a bounded retry loop for scan completion wakes
// whose presentation arbitration or acknowledgment encountered a transient error.
func startPendingScanRetryLoop(ctx context.Context, scans *coordinatorcontrol.Scans) func(context.Context) error {
	if scans == nil {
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
				if scans.PendingRetryCount() > 0 {
					_ = scans.RetryPending(loopCtx)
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
