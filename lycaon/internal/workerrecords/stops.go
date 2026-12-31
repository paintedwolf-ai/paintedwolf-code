package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
)

// StopRequester says who asked for a stop.
type StopRequester string

const (
	StopByCoordinator StopRequester = "coordinator"
	StopByPerson      StopRequester = "person"
	StopByHost        StopRequester = "host"
)

// Stop is one request to end a job. Its ID tells a repetition, which changes
// nothing, from another stop, which also covers the messages sent in between.
type Stop struct {
	ID     string
	By     StopRequester
	Reason string
}

// NewStop is a stop that nothing repeats under its ID.
func NewStop(by StopRequester, reason string) Stop {
	return Stop{ID: uuid.NewString(), By: by, Reason: reason}
}

// JobStop is what the stops recorded for a job amount to.
type JobStop struct {
	// MessageSeq is the worker's last message at the latest stop.
	MessageSeq    int64
	ByCoordinator bool
	Reason        string
}

// RecordStopTx records a stop for a job that has not ended. The job never
// starts or repeats work afterwards. A person's or the host's stop also fences
// it; a running worker closes out for the coordinator's stop, so that one
// fences the job only when no executor holds it. The result says whether the
// job is fenced.
func RecordStopTx(ctx context.Context, q *db.Queries, jobID string, stop Stop, at string) (bool, error) {
	if _, err := q.InsertWorkerStop(ctx, db.InsertWorkerStopParams{
		ID: stop.ID, RequestedBy: string(stop.By), Reason: strings.TrimSpace(stop.Reason), RequestedAt: at, JobID: jobID,
	}); err != nil {
		return false, err
	}
	if stop.By == StopByCoordinator {
		n, err := q.FenceIdleWorkerJob(ctx, db.FenceIdleWorkerJobParams{RequestedAt: nullString(at), ID: jobID})
		return n == 1, err
	}
	n, err := q.RequestWorkerCancellation(ctx, db.RequestWorkerCancellationParams{RequestedAt: nullString(at), ID: jobID})
	return n == 1, err
}

// ReadJobStop reports the stops recorded for a job, or nil when nobody asked.
func ReadJobStop(ctx context.Context, q *db.Queries, jobID string) (*JobStop, error) {
	rows, err := q.ListWorkerJobStops(ctx, jobID)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	out := &JobStop{}
	for _, row := range rows {
		out.MessageSeq = max(out.MessageSeq, row.MessageSeq)
		out.ByCoordinator = out.ByCoordinator || StopRequester(row.RequestedBy) == StopByCoordinator
		if row.Reason != "" {
			out.Reason = row.Reason
		}
	}
	return out, nil
}

// StopReceipt records the job chosen by a coordinator stop operation so a
// repeated call with the same operation ID always refers to that job.
type StopReceipt struct {
	WorkerID string `json:"worker_id"`
	JobID    string `json:"job_id,omitempty"`
	Withdraw bool   `json:"withdraw,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

const requestStopKind = "request_stop"

// RequestStop records the coordinator's stop for the worker's unsettled round
// and binds the operation ID to the chosen job so repeating the call never
// stops a later round.
func (s *Store) RequestStop(ctx context.Context, actor Actor, op Op, workerID, reason string) (string, error) {
	return s.requestStop(ctx, actor, op, workerID, reason, false)
}

// RequestWithdrawStop also closes the worker: here when no round is
// unsettled, and otherwise with the settlement of the round it stops.
func (s *Store) RequestWithdrawStop(ctx context.Context, actor Actor, op Op, workerID, reason string) (string, error) {
	return s.requestStop(ctx, actor, op, workerID, reason, true)
}

func (s *Store) requestStop(ctx context.Context, actor Actor, op Op, workerID, reason string, withdraw bool) (string, error) {
	trimmedReason := strings.TrimSpace(reason)
	closeReason := trimmedReason
	if withdraw && closeReason == "" {
		closeReason = CloseWithdrawn
	}
	req := struct {
		WorkerID string `json:"worker_id"`
		Reason   string `json:"reason"`
		Withdraw bool   `json:"withdraw,omitempty"`
	}{WorkerID: strings.TrimSpace(workerID), Reason: trimmedReason, Withdraw: withdraw}
	rec, err := run(ctx, s, actor, op, requestStopKind, req, func(q *db.Queries, _ *sql.Tx) (StopReceipt, error) {
		w, err := coordinatorWorker(ctx, q, actor, workerID)
		if err != nil {
			return StopReceipt{}, err
		}
		receipt := StopReceipt{WorkerID: w.ID, Withdraw: withdraw, Reason: closeReason}
		round, err := q.GetUnsettledWorkerRound(ctx, w.ID)
		if db.IsNoRows(err) {
			if withdraw {
				err = closeWorker(ctx, q, w.ID, actor.PrincipalID, closeReason, s.stamp())
			} else {
				err = nil
			}
			return receipt, err
		}
		if err != nil {
			return StopReceipt{}, err
		}
		receipt.JobID = round.JobID
		_, err = RecordStopTx(ctx, q, round.JobID, Stop{ID: op.ID, By: StopByCoordinator, Reason: reason}, s.stamp())
		return receipt, err
	})
	if err != nil {
		return "", err
	}
	return rec.JobID, nil
}

// RecordedStop returns what an earlier call with the same operation ID asked for.
func (s *Store) RecordedStop(ctx context.Context, actor Actor, op Op) (StopReceipt, bool, error) {
	kind, raw, found, err := s.Operation(ctx, actor, op)
	if err != nil || !found {
		return StopReceipt{}, false, err
	}
	if kind != requestStopKind {
		return StopReceipt{}, false, ErrOperationConflict
	}
	var receipt StopReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return StopReceipt{}, false, fmt.Errorf("decode stop %s: %w", op.ID, err)
	}
	return receipt, true, nil
}

// ReadWithdrawal returns the stop of a job that withdraws its worker, or nil.
// The operation that asked for the stop is its only record of that.
func ReadWithdrawal(ctx context.Context, q *db.Queries, jobID string) (*StopReceipt, error) {
	stops, err := q.ListWorkerJobStops(ctx, jobID)
	if err != nil {
		return nil, err
	}
	for _, stop := range slices.Backward(stops) {
		if StopRequester(stop.RequestedBy) != StopByCoordinator {
			continue
		}
		op, err := q.GetWorkerOperation(ctx, stop.ID)
		if db.IsNoRows(err) || (err == nil && op.Kind != requestStopKind) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var receipt StopReceipt
		if err := json.Unmarshal([]byte(op.ReceiptJson), &receipt); err != nil {
			return nil, fmt.Errorf("decode stop %s: %w", stop.ID, err)
		}
		if receipt.Withdraw {
			return &receipt, nil
		}
	}
	return nil, nil
}

// FinishWithdrawal closes the worker of a withdrawal whose round just settled,
// with the queries of the settlement's transaction.
func FinishWithdrawal(ctx context.Context, q *db.Queries, withdrawal *StopReceipt, closedBy, at string) error {
	return closeWorker(ctx, q, withdrawal.WorkerID, closedBy, withdrawal.Reason, at)
}

// RequestedStop returns the reason of the coordinator's stop that the running
// round of childSessionID has yet to close out for.
func (s *Store) RequestedStop(ctx context.Context, childSessionID string) (reason string, requested bool, err error) {
	reason, err = s.q.GetRequestedWorkerStop(ctx, nullString(strings.TrimSpace(childSessionID)))
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return reason, err == nil, err
}
