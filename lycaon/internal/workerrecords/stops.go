package workerrecords

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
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
	MessageSeq          int64
	ByCoordinator       bool
	ByPerson            bool
	coordinatorRequests []string
	Reason              string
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
		if StopRequester(row.RequestedBy) == StopByCoordinator {
			out.ByCoordinator = true
			out.coordinatorRequests = append(out.coordinatorRequests, row.ID)
		}
		if StopRequester(row.RequestedBy) == StopByPerson {
			out.ByPerson = true
		}
		// The host fences a job for a stop it was asked for, which needs no reason of its own.
		if row.Reason != "" || StopRequester(row.RequestedBy) != StopByHost {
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
// stops a later round. With withdraw it also closes the worker: here when no
// round is unsettled, and otherwise with the settlement of the round it stops.
func (s *Store) RequestStop(ctx context.Context, actor Actor, op Op, workerID, reason string, withdraw bool) (string, error) {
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

// RequestedStop returns the reason of the coordinator's stop that the running
// round of childSessionID has yet to close out for.
func (s *Store) RequestedStop(ctx context.Context, childSessionID string) (reason string, requested bool, err error) {
	reason, err = s.q.GetRequestedWorkerStop(ctx, nullString(strings.TrimSpace(childSessionID)))
	if db.IsNoRows(err) {
		return "", false, nil
	}
	return reason, err == nil, err
}

// JobStop returns the stop requests recorded for the job.
func (s *Store) JobStop(ctx context.Context, jobID string) (*JobStop, error) {
	return ReadJobStop(ctx, s.q, jobID)
}

// MarkTextCopied marks workers holding text copied from a saved record.
func (s *Store) MarkTextCopied(ctx context.Context, workerID string) error {
	_, err := s.q.SetWorkerTextCopied(ctx, db.SetWorkerTextCopiedParams{UpdatedAt: s.stamp(), ID: workerID})
	return err
}

// Withdrawal is the recorded intent to close a worker at settlement.
type Withdrawal struct{ workerID, session, reason string }

// Withdrawal finds the operation that withdrew the worker. A stop may have
// been recorded directly by the host with no worker operation. Its reason
// alone cannot establish withdrawal.
func (s *JobStop) Withdrawal(ctx context.Context, q *db.Queries, w db.Workers, jobID string) (*Withdrawal, error) {
	if s == nil || w.ClosedAt.Valid {
		return nil, nil
	}
	for _, id := range s.coordinatorRequests {
		op, err := q.GetWorkerOperation(ctx, id)
		if db.IsNoRows(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if op.SessionID != w.SessionID || op.Kind != requestStopKind {
			continue
		}
		var receipt StopReceipt
		if err := json.Unmarshal([]byte(op.ReceiptJson), &receipt); err != nil {
			return nil, fmt.Errorf("decode stop %s: %w", id, err)
		}
		if receipt.JobID == jobID && receipt.WorkerID == w.ID && receipt.Withdraw {
			return &Withdrawal{workerID: w.ID, session: w.SessionID, reason: receipt.Reason}, nil
		}
	}
	return nil, nil
}

// Settle closes the withdrawn worker in the transaction that
// settles its last round. A process restart between request and settlement
// cannot reopen the worker.
func (r *Withdrawal) Settle(ctx context.Context, q *db.Queries, now string) error {
	if r == nil {
		return nil
	}
	return closeWorker(ctx, q, r.workerID, r.session, r.reason, now)
}

// PersonWithdrawal closes an open worker for a person's stop when the worker
// never started.
func (s *JobStop) PersonWithdrawal(w db.Workers) *Withdrawal {
	if s == nil || !s.ByPerson || w.ClosedAt.Valid {
		return nil
	}
	reason := strings.TrimSpace(s.Reason)
	if reason == "" {
		reason = CloseWithdrawn
	}
	return &Withdrawal{workerID: w.ID, session: w.SessionID, reason: reason}
}
