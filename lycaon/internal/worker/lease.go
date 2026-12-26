package worker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const workerClaimLease = 45 * time.Second
const workerClaimExpiredError = "worker interrupted after its host lease expired"

var ErrClaimLost = fmt.Errorf("worker claim lost")

func (s *SQLStore) RenewClaim(ctx context.Context, jobID, claimToken string) (bool, error) {
	now := time.Now().UTC()
	rows, err := s.queries.RenewWorkerClaim(ctx, db.RenewWorkerClaimParams{
		HeartbeatAt: db.NullString(timelayout.Format(now)), LeaseExpiresAt: db.NullString(timelayout.Format(now.Add(workerClaimLease))),
		ID: jobID, ClaimToken: db.NullString(claimToken),
	})
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

// Lease recovery uses ordinary queue transitions, including session admission. A damaged job fails
// with its damage as the reason: no later attempt reads it whole. A lease that does not say when it
// ends counts as expired, since an execution that still runs writes a new one.
func recoverExpiredWorkerJobs(ctx context.Context, queue WorkerQueue, ids []string) ([]api.WorkerTask, error) {
	var recovered []api.WorkerTask
	var errs []error
	for _, id := range ids {
		task, ok, damage := queue.ReadTask(ctx, id)
		task, err := jobstate.Readable(task, damage)
		if err != nil {
			errs = append(errs, fmt.Errorf("read worker %s to recover its claim: %w", id, err))
			continue
		}
		ok = ok || damage != nil
		canceled, err := isJobCancellationRequested(ctx, queue, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("read worker %s cancellation: %w", id, err))
			continue
		}
		if !ok || task.Status != api.WorkerStatusRunning || canceled || (task.Lease.LeaseExpiresAt == nil && damage == nil) ||
			(task.Lease.LeaseExpiresAt != nil && task.Lease.LeaseExpiresAt.After(time.Now())) {
			continue
		}
		var won bool
		if damage != nil {
			won, err = queue.Fail(ctx, task, fmt.Errorf("%s: %w", workerClaimExpiredError, damage))
		} else {
			won, _, err = settleFailedClaim(ctx, queue, task, errors.New(workerClaimExpiredError))
		}
		if errors.Is(err, lifecycle.ErrStopping) {
			won, err = queue.RequestClaimCancellation(ctx, task)
			if err == nil && won {
				stopCtx, cancel := context.WithTimeout(ctx, workerOutcomeDeliveryLimit)
				err = queue.Cancel(stopCtx, id, nil)
				cancel()
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("recover worker %s claim: %w", id, err))
			continue
		}
		if won {
			current, ok, err := readForStop(ctx, queue, id)
			if err != nil {
				errs = append(errs, fmt.Errorf("read recovered worker %s: %w", id, err))
			} else if ok && current.Status.IsUnsuccessful() {
				recovered = append(recovered, *current)
			}
		}
	}
	return recovered, errors.Join(errs...)
}

// A persisted stop still joins any surviving local runtime before cleanup.
func (q *SQLQueue) recoverCancellations(ctx context.Context) ([]api.WorkerTask, error) {
	ids, err := q.store.queries.ListInterruptedWorkerCancellationIDs(ctx, db.NullString(timelayout.Format(time.Now().UTC())))
	if err != nil {
		return nil, err
	}
	return recoverCancellationJobs(ctx, q, ids)
}

func recoverCancellationJobs(ctx context.Context, queue WorkerQueue, ids []string) ([]api.WorkerTask, error) {
	var recovered []api.WorkerTask
	var errs []error
	for _, id := range ids {
		// An active local execution settles its own cancellation when it exits.
		if queueHasActiveExecution(queue, id) {
			continue
		}
		stopCtx, cancel := context.WithTimeout(ctx, workerOutcomeDeliveryLimit)
		err := queue.Cancel(stopCtx, id, nil)
		cancel()
		if err != nil {
			errs = append(errs, fmt.Errorf("recover worker %s cancellation: %w", id, err))
			continue
		}
		if task, ok, err := readForStop(ctx, queue, id); err != nil {
			errs = append(errs, fmt.Errorf("read stopped worker %s: %w", id, err))
		} else if ok && task.Status == api.WorkerStatusCanceled {
			recovered = append(recovered, *task)
		}
	}
	return recovered, errors.Join(errs...)
}

func setQueueActiveExecution(queue WorkerQueue, fn func(jobID string) bool) {
	if q, ok := queue.(*SQLQueue); ok {
		q.mu.Lock()
		q.activeExecution = fn
		q.mu.Unlock()
	}
}

func queueHasActiveExecution(queue WorkerQueue, jobID string) bool {
	var fn func(string) bool
	if q, ok := queue.(*SQLQueue); ok && q != nil {
		q.mu.Lock()
		fn = q.activeExecution
		q.mu.Unlock()
	}
	return fn != nil && fn(jobID)
}

// isJobCancellationRequested reports a recorded stop. An error leaves it unknown whether there is one.
func isJobCancellationRequested(ctx context.Context, queue WorkerQueue, jobID string) (bool, error) {
	switch q := queue.(type) {
	case *SQLQueue:
		if q == nil || q.store == nil {
			return false, nil
		}
		fenceCtx, cancelFence := cancellationFenceContext(ctx)
		defer cancelFence()
		queryCtx, cancel := context.WithTimeout(fenceCtx, sqlQueueGetTimeout)
		defer cancel()
		row, err := q.store.queries.GetWorkerJob(queryCtx, jobID)
		if db.IsNoRows(err) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return row.CancelRequestedAt.Valid || row.Status == string(api.WorkerStatusCanceled), nil
	default:
		if queue == nil {
			return false, nil
		}
		cur, ok, err := queue.ReadTask(ctx, jobID)
		return ok && cur.Status == api.WorkerStatusCanceled, err
	}
}

func (q *SQLQueue) RenewClaim(ctx context.Context, jobID, claimToken string) (bool, error) {
	return q.store.RenewClaim(ctx, jobID, claimToken)
}

// RecoverExpiredClaims tears down workspaces for terminal recoveries.
func (q *SQLQueue) RecoverExpiredClaims(ctx context.Context) ([]api.WorkerTask, error) {
	canceled, cancelErr := q.recoverCancellations(ctx)
	ids, err := q.store.queries.ListExpiredWorkerJobIDs(ctx, db.NullString(timelayout.Format(time.Now().UTC())))
	if err != nil {
		return canceled, errors.Join(cancelErr, err)
	}
	recovered, err := recoverExpiredWorkerJobs(ctx, q, ids)
	return append(canceled, recovered...), errors.Join(cancelErr, err)
}

var _ WorkerQueue = (*SQLQueue)(nil)
