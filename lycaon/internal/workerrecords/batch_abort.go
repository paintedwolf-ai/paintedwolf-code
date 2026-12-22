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
)

func batchAbortIntentOpID(batchID string) string {
	return "topology:" + strings.TrimSpace(batchID) + ":abort:intent"
}

func batchAbortOutcomeOpID(batchID string) string {
	return "topology:" + strings.TrimSpace(batchID) + ":abort:outcome"
}

// RecordBatchAbortIntent persists the first abort intent for batchID under
// stable operation identity. Retries replay the originally recorded intent.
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
		PreCanceledJobIDs:  sortedUniqueStrings(intent.PreCanceledJobIDs),
		PreClosedWorkerIDs: sortedUniqueStrings(intent.PreClosedWorkerIDs),
	}
	req := struct {
		BatchID string `json:"batch_id"`
	}{BatchID: batchID}
	return run(ctx, s, actor, Op{ID: batchAbortIntentOpID(batchID)}, opKindBatchAbortIntent, req, func(_ *db.Queries, _ *sql.Tx) (BatchAbortIntent, error) {
		return normalized, nil
	})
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
