package watch

import (
	"context"
	"log/slog"

	"github.com/lycaon/lycaon/pkg/api"
)

// FactDelivery hands the facts of producers to the watches that wait for them.
// A producer cannot act on a failure, so each one is retried or logged here.
type FactDelivery struct{ store *Store }

// Deliveries returns the delivery of producer facts to the watches of the store.
func (s *Store) Deliveries() FactDelivery { return FactDelivery{store: s} }

// RunOrRetry runs a state-rechecking step once; on retryable failure it
// schedules fn on the deadline heap under key and logs the error so callers
// have no error left to drop.
func (d FactDelivery) RunOrRetry(ctx context.Context, key string, fn func(context.Context) error) {
	if !d.store.Configured() || fn == nil {
		return
	}
	err := fn(ctx)
	if err == nil {
		return
	}
	d.store.deadlines.scheduleEventRetry(ctx, key, err, fn)
}

// ProcessOutput evaluates retained-output advancement, exit, and handle
// loss for process_output watches, scheduling KindProducerReplay internally on
// any failure.
func (d FactDelivery) ProcessOutput(ctx context.Context, sessionID, handle string) {
	if err := d.store.NotifyProcessOutput(ctx, sessionID, handle); err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch process output dropped on non-retryable error", "session_id", sessionID, "handle", handle, "error", err)
	}
}

// WorkerDecisionOpened delivers an open worker decision to matching
// watches, scheduling KindProducerReplay internally on any failure.
func (d FactDelivery) WorkerDecisionOpened(ctx context.Context, parentSessionID, workerHandle, jobID string, req api.WorkerDecisionRequest) bool {
	claimed, err := d.store.RecordWorkerDecisionOpened(ctx, parentSessionID, workerHandle, jobID, req)
	if err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch worker decision open dropped on non-retryable error", "session_id", parentSessionID, "error", err)
	}
	return claimed
}

// WorkerDecisionClosed updates the observed decision status on matching
// watches, scheduling session replay internally on any retryable failure.
func (d FactDelivery) WorkerDecisionClosed(ctx context.Context, parentSessionID, workerHandle, jobID, status string) {
	if err := d.store.RecordWorkerDecisionClosed(ctx, parentSessionID, workerHandle, jobID, status); err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch worker decision close dropped on non-retryable error", "session_id", parentSessionID, "error", err)
	}
}

// WorkerEvent delivers a worker watch event, scheduling per-watch
// replay (or bounded retry for transient notices/messages) on failure and
// returning whether any live watch waits for this event.
func (d FactDelivery) WorkerEvent(ctx context.Context, parentSessionID string, ev WorkerWatchEvent) bool {
	claimed, err := d.store.RecordWorkerEvent(ctx, parentSessionID, ev)
	if err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch worker event dropped on non-retryable error", "session_id", parentSessionID, "error", err)
	}
	return claimed
}

// ScanDone delivers a finished code scan to matching live watches,
// scheduling KindProducerReplay internally on any failure.
func (d FactDelivery) ScanDone(ctx context.Context, sessionID string, scan ScanDoneFact) bool {
	claimed, err := d.store.RecordScanDone(ctx, sessionID, scan)
	if err != nil && isNonRetryableError(err) {
		slog.WarnContext(ctx, "watch scan done dropped on non-retryable error", "session_id", sessionID, "error", err)
	}
	return claimed
}
