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

// abortPart is one recorded step of a batch abort.
type abortPart string

const (
	abortIntent  abortPart = "intent"
	abortOutcome abortPart = "outcome"
	abortJob     abortPart = "job"
	abortHeldJob abortPart = "held"
	abortWorker  abortPart = "worker"
)

// batchAbortOpID names the operation that records one part of a batch's abort.
// The same names are looked up after a restart. id is empty for the parts that
// belong to the whole batch.
func batchAbortOpID(batchID string, part abortPart, id string) string {
	name := "topology:" + strings.TrimSpace(batchID) + ":abort:" + string(part)
	if id = strings.TrimSpace(id); id != "" {
		name += ":" + id
	}
	return name
}

// workerBatchAbortOpID is found from the worker alone: a restarted host does
// not know the batch yet.
func workerBatchAbortOpID(workerID string) string {
	return "topology:worker:" + strings.TrimSpace(workerID) + ":abort"
}

// JobAbort is the batch abort that a job is canceled for. The queue records it
// in the transaction that cancels the job, so a restarted host can tell an
// aborted job from one that somebody canceled on its own.
type JobAbort struct {
	Actor   Actor
	BatchID string
	// HeldUnitID names the unit of a job that was canceled before it had a
	// round. No record leads from the unit to such a job.
	HeldUnitID string
}

type jobAbortReceipt struct {
	BatchID string `json:"batch_id"`
	JobID   string `json:"job_id"`
}

// Record writes the receipt of jobID's cancellation in the caller's transaction.
func (a JobAbort) Record(ctx context.Context, q *db.Queries, jobID, at string) error {
	if err := a.Actor.check(); err != nil {
		return fmt.Errorf("batch abort receipt: %w", err)
	}
	receipt := jobAbortReceipt{BatchID: strings.TrimSpace(a.BatchID), JobID: strings.TrimSpace(jobID)}
	if receipt.BatchID == "" || receipt.JobID == "" {
		return fmt.Errorf("batch abort receipt: batch and job required")
	}
	id := batchAbortOpID(receipt.BatchID, abortJob, receipt.JobID)
	if strings.TrimSpace(a.HeldUnitID) != "" {
		id = batchAbortOpID(receipt.BatchID, abortHeldJob, a.HeldUnitID)
	}
	return insertReceipt(ctx, q, a.Actor, id, db.WorkerOperationBatchAbortJob, receipt, at)
}

func insertReceipt(ctx context.Context, q *db.Queries, actor Actor, id, kind string, receipt any, at string) error {
	digest, err := requestDigest(kind, actor, receipt)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return q.InsertWorkerOperation(ctx, db.InsertWorkerOperationParams{
		OperationID: id, SessionID: actor.SessionID, Kind: kind, RequestDigest: digest,
		ReceiptJson: string(raw), CreatedAt: at,
	})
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
	return run(ctx, s, actor, Op{ID: batchAbortOpID(batchID, abortIntent, "")}, db.WorkerOperationBatchAbortIntent, req, func(q *db.Queries, _ *sql.Tx) (BatchAbortIntent, error) {
		for _, workerID := range normalized.WorkerIDs {
			link := workerBatchAbort{BatchID: batchID, WorkerID: workerID}
			if err := insertReceipt(ctx, q, actor, workerBatchAbortOpID(workerID), db.WorkerOperationBatchAbortWorker, link, s.stamp()); err != nil {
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
	if kind != db.WorkerOperationBatchAbortWorker {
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
	kind, raw, ok, err := s.Operation(ctx, actor, batchAbortOpID(batchID, abortIntent, ""))
	if err != nil || !ok {
		return BatchAbortIntent{}, false, err
	}
	if kind != db.WorkerOperationBatchAbortIntent {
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
	return run(ctx, s, actor, Op{ID: batchAbortOpID(batchID, abortOutcome, "")}, db.WorkerOperationBatchAbortOutcome, req, func(_ *db.Queries, _ *sql.Tx) (BatchAbortOutcome, error) {
		return normalized, nil
	})
}

// BatchAbortOutcome loads any durable terminal abort outcome recorded for batchID.
func (s *Store) BatchAbortOutcome(ctx context.Context, actor Actor, batchID string) (BatchAbortOutcome, bool, error) {
	batchID = strings.TrimSpace(batchID)
	if batchID == "" {
		return BatchAbortOutcome{}, false, nil
	}
	kind, raw, ok, err := s.Operation(ctx, actor, batchAbortOpID(batchID, abortOutcome, ""))
	if err != nil || !ok {
		return BatchAbortOutcome{}, false, err
	}
	if kind != db.WorkerOperationBatchAbortOutcome {
		return BatchAbortOutcome{}, false, ErrOperationConflict
	}
	var outcome BatchAbortOutcome
	if err := json.Unmarshal(raw, &outcome); err != nil {
		return BatchAbortOutcome{}, false, fmt.Errorf("decode batch abort outcome: %w", err)
	}
	return outcome, true, nil
}

// BatchAbortUnit identifies what an abort may have ended for one unit.
type BatchAbortUnit struct {
	UnitID, WorkerID, JobID string
}

// CloseForBatchAbort closes the worker of a unit that has no job left to cancel.
func (s *Store) CloseForBatchAbort(ctx context.Context, actor Actor, batchID, reason string, unit BatchAbortUnit) error {
	_, err := s.Close(ctx, actor, Op{ID: batchAbortOpID(batchID, abortWorker, unit.UnitID)}, unit.WorkerID, reason)
	return err
}

// BatchAbortEnded reports whether the abort itself ended any of the units,
// rather than finding all of them ended.
func (s *Store) BatchAbortEnded(ctx context.Context, actor Actor, intent BatchAbortIntent, units []BatchAbortUnit) (bool, error) {
	for _, u := range units {
		ids := []string{batchAbortOpID(intent.BatchID, abortHeldJob, u.UnitID)}
		if u.JobID != "" && !slices.Contains(intent.PreCanceledJobIDs, u.JobID) {
			ids = append(ids, batchAbortOpID(intent.BatchID, abortJob, u.JobID))
		}
		if u.WorkerID != "" && !slices.Contains(intent.PreClosedWorkerIDs, u.WorkerID) {
			ids = append(ids, batchAbortOpID(intent.BatchID, abortWorker, u.UnitID))
		}
		for _, id := range ids {
			if _, _, found, err := s.Operation(ctx, actor, id); err != nil || found {
				return found, err
			}
		}
	}
	return false, nil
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
