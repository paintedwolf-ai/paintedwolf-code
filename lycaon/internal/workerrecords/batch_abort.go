package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
)

// BatchAbortIntent records durable abort intent for a topology batch before any
// unit cancellation runs, together with any units that were already canceled or
// closed prior to the abort so retries and restarts can prove which transition won.
type BatchAbortIntent struct {
	BatchID            string   `json:"batch_id"`
	Reason             string   `json:"reason"`
	WorkerIDs          []string `json:"worker_ids,omitempty"`
	PreCanceledJobIDs  []string `json:"pre_canceled_job_ids,omitempty"`
	PreClosedWorkerIDs []string `json:"pre_closed_worker_ids,omitempty"`
}

// BatchAbortOutcome records the durable terminal outcome reconciled for a
// topology batch after abort intent was persisted.
type BatchAbortOutcome struct {
	BatchID string `json:"batch_id"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
}

const (
	opKindBatchAbortIntent  = "topology_batch_abort_intent"
	opKindBatchAbortOutcome = "topology_batch_abort_outcome"
	opKindWorkerBatchAbort  = "topology_worker_batch_abort"
)

func batchAbortIntentOpID(batchID string) string {
	return "topology:" + strings.TrimSpace(batchID) + ":abort:intent"
}

func batchAbortOutcomeOpID(batchID string) string {
	return "topology:" + strings.TrimSpace(batchID) + ":abort:outcome"
}

func workerBatchAbortOpID(workerID string) string {
	return "topology:worker:" + strings.TrimSpace(workerID) + ":abort"
}

type workerBatchAbort struct {
	BatchID  string `json:"batch_id"`
	WorkerID string `json:"worker_id"`
}

// RecordBatchAbortIntent persists the first abort intent for batchID under
// stable operation identity. Retries replay the originally recorded intent.
// Each worker's batch is recorded with it: a restarted host rebuilds a batch
// from its workers and has no other record of the ID the intent is kept under.
func (s *Store) RecordBatchAbortIntent(ctx context.Context, actor Actor, intent BatchAbortIntent) (BatchAbortIntent, error) {
	batchID := strings.TrimSpace(intent.BatchID)
	if batchID == "" {
		return BatchAbortIntent{}, fmt.Errorf("batch id required")
	}
	reason := strings.TrimSpace(intent.Reason)
	if reason == "" {
		reason = "aborted"
	}
	normalized := BatchAbortIntent{
		BatchID:            batchID,
		Reason:             reason,
		WorkerIDs:          sortedUniqueStrings(intent.WorkerIDs),
		PreCanceledJobIDs:  sortedUniqueStrings(intent.PreCanceledJobIDs),
		PreClosedWorkerIDs: sortedUniqueStrings(intent.PreClosedWorkerIDs),
	}
	req := struct {
		BatchID string `json:"batch_id"`
	}{BatchID: batchID}
	return run(ctx, s, actor, Op{ID: batchAbortIntentOpID(batchID)}, opKindBatchAbortIntent, req, func(q *db.Queries, _ *sql.Tx) (BatchAbortIntent, error) {
		for _, workerID := range normalized.WorkerIDs {
			link := workerBatchAbort{BatchID: batchID, WorkerID: workerID}
			digest, err := requestDigest(opKindWorkerBatchAbort, actor, link)
			if err != nil {
				return BatchAbortIntent{}, err
			}
			raw, err := json.Marshal(link)
			if err != nil {
				return BatchAbortIntent{}, err
			}
			if err := q.InsertWorkerOperation(ctx, db.InsertWorkerOperationParams{
				OperationID: workerBatchAbortOpID(workerID), SessionID: actor.SessionID, Kind: opKindWorkerBatchAbort,
				RequestDigest: digest, ReceiptJson: string(raw), CreatedAt: s.stamp(),
			}); err != nil {
				return BatchAbortIntent{}, err
			}
		}
		return normalized, nil
	})
}

// AbortedBatchOfWorker returns the batch whose recorded abort covers workerID.
func (s *Store) AbortedBatchOfWorker(ctx context.Context, actor Actor, workerID string) (string, bool, error) {
	kind, raw, ok, err := s.Operation(ctx, actor, workerBatchAbortOpID(workerID))
	if err != nil || !ok {
		return "", false, err
	}
	if kind != opKindWorkerBatchAbort {
		return "", false, ErrOperationConflict
	}
	var link workerBatchAbort
	if err := json.Unmarshal(raw, &link); err != nil {
		return "", false, fmt.Errorf("decode worker batch abort: %w", err)
	}
	return link.BatchID, true, nil
}

// BatchAbortIntent loads any durable abort intent recorded for batchID.
func (s *Store) BatchAbortIntent(ctx context.Context, actor Actor, batchID string) (BatchAbortIntent, bool, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return BatchAbortIntent{}, false, nil
	}
	kind, raw, ok, err := s.Operation(ctx, actor, batchAbortIntentOpID(batchID))
	if err != nil || !ok {
		return BatchAbortIntent{}, false, err
	}
	if kind != opKindBatchAbortIntent {
		return BatchAbortIntent{}, false, ErrOperationConflict
	}
	var intent BatchAbortIntent
	if err := json.Unmarshal(raw, &intent); err != nil {
		return BatchAbortIntent{}, false, fmt.Errorf("decode batch abort intent: %w", err)
	}
	return intent, true, nil
}

// RecordBatchAbortOutcome persists the first reconciled terminal outcome for
// batchID under stable operation identity. Retries replay the original outcome.
func (s *Store) RecordBatchAbortOutcome(ctx context.Context, actor Actor, outcome BatchAbortOutcome) (BatchAbortOutcome, error) {
	batchID := strings.TrimSpace(outcome.BatchID)
	if batchID == "" {
		return BatchAbortOutcome{}, fmt.Errorf("batch id required")
	}
	status := strings.TrimSpace(outcome.Status)
	if status == "" {
		return BatchAbortOutcome{}, fmt.Errorf("batch outcome status required")
	}
	normalized := BatchAbortOutcome{
		BatchID: batchID,
		Status:  status,
		Reason:  strings.TrimSpace(outcome.Reason),
	}
	req := struct {
		BatchID string `json:"batch_id"`
	}{BatchID: batchID}
	return run(ctx, s, actor, Op{ID: batchAbortOutcomeOpID(batchID)}, opKindBatchAbortOutcome, req, func(_ *db.Queries, _ *sql.Tx) (BatchAbortOutcome, error) {
		return normalized, nil
	})
}

// BatchAbortOutcome loads any durable terminal abort outcome recorded for batchID.
func (s *Store) BatchAbortOutcome(ctx context.Context, actor Actor, batchID string) (BatchAbortOutcome, bool, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return BatchAbortOutcome{}, false, nil
	}
	kind, raw, ok, err := s.Operation(ctx, actor, batchAbortOutcomeOpID(batchID))
	if err != nil || !ok {
		return BatchAbortOutcome{}, false, err
	}
	if kind != opKindBatchAbortOutcome {
		return BatchAbortOutcome{}, false, ErrOperationConflict
	}
	var outcome BatchAbortOutcome
	if err := json.Unmarshal(raw, &outcome); err != nil {
		return BatchAbortOutcome{}, false, fmt.Errorf("decode batch abort outcome: %w", err)
	}
	return outcome, true, nil
}

func sortedUniqueStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}
