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
	"github.com/lycaon/lycaon/internal/workerrecords"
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

// Lease recovery uses ordinary queue transitions, including session admission.
func recoverExpiredWorkerJobs(ctx context.Context, queue WorkerQueue, tasks WorkerTasks, ids []string) ([]api.WorkerTask, error) {
	var recovered []api.WorkerTask
	var errs []error
	for _, id := range ids {
		// A lease expires when renewals fail or the machine sleeps. The execution
		// keeps its claim, and gives it up itself when it exits.
		if queueHasActiveExecution(queue, id) {
			continue
		}
		task, ok, err := tasks.ReadTask(ctx, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("read worker %s to recover its claim: %w", id, err))
			continue
		}
		if !ok || task.Status != api.WorkerStatusRunning || jobstate.LeaseHeld(task.LeaseExpiresAt, time.Now()) {
			continue
		}
		// A stopped job is settled by its stop, not repeated.
		if state, err := readJobStopState(ctx, queue, tasks, id); err != nil {
			errs = append(errs, fmt.Errorf("recover worker %s claim: %w", id, err))
			continue
		} else if state.stopped {
			continue
		}
		expired := errors.New(workerClaimExpiredError)
		lostAgain, err := queue.TurnLostAgain(ctx, id)
		if err != nil {
			errs = append(errs, fmt.Errorf("recover worker %s claim: %w", id, err))
			continue
		}
		if lostAgain {
			expired = &PermanentExecutionError{Err: expired}
		}
		// No execution here holds the claim, so nobody here has programs to end.
		won, _, err := settleFailedClaim(ctx, queue, tasks, task, expired, func() error { return nil })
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
			if current, ok, err := tasks.ReadTask(ctx, id); err != nil {
				errs = append(errs, fmt.Errorf("read recovered worker %s: %w", id, err))
			} else if ok && current.Status.IsUnsuccessful() {
				recovered = append(recovered, *current)
			}
		}
	}
	return recovered, errors.Join(errs...)
}

// A persisted stop still joins any surviving local runtime before cleanup.
func recoverCancellations(ctx context.Context, queue *SQLQueue) ([]api.WorkerTask, error) {
	ids, err := queue.store.queries.ListInterruptedWorkerCancellationIDs(ctx, db.NullString(timelayout.Format(time.Now().UTC())))
	if err != nil {
		return nil, err
	}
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
		if task, ok, err := readTaskForCancel(ctx, queue.reads, id); err != nil {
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

// jobStopState is what the records say about ending a job.
type jobStopState struct {
	// fenced means no execution outcome of the job may commit any more.
	fenced bool
	// stopped means somebody asked for the job's end. A running worker may still
	// deliver, but the job never starts or repeats work.
	stopped bool
}

func readJobStopState(ctx context.Context, queue WorkerQueue, tasks WorkerTasks, jobID string) (jobStopState, error) {
	q, ok := queue.(*SQLQueue)
	if !ok {
		if tasks == nil {
			return jobStopState{}, nil
		}
		task, found, err := tasks.ReadTask(ctx, jobID)
		canceled := found && task.Status == api.WorkerStatusCanceled
		return jobStopState{fenced: canceled, stopped: canceled}, err
	}
	fenceCtx, cancelFence := cancellationFenceContext(ctx)
	defer cancelFence()
	row, err := q.store.queries.GetWorkerJob(fenceCtx, jobID)
	if db.IsNoRows(err) {
		return jobStopState{}, nil
	}
	if err != nil {
		return jobStopState{}, err
	}
	if row.CancelRequestedAt.Valid || row.Status == string(api.WorkerStatusCanceled) {
		return jobStopState{fenced: true, stopped: true}, nil
	}
	stop, err := workerrecords.ReadJobStop(fenceCtx, q.store.queries, jobID)
	return jobStopState{stopped: stop != nil}, err
}

func (q *SQLQueue) RenewClaim(ctx context.Context, jobID, claimToken string) (bool, error) {
	return q.store.RenewClaim(ctx, jobID, claimToken)
}

// RecoverExpiredClaims tears down workspaces for terminal recoveries.
func (q *SQLQueue) RecoverExpiredClaims(ctx context.Context) ([]api.WorkerTask, error) {
	canceled, cancelErr := recoverCancellations(ctx, q)
	ids, err := q.store.queries.ListExpiredWorkerJobIDs(ctx, db.NullString(timelayout.Format(time.Now().UTC())))
	if err != nil {
		return canceled, errors.Join(cancelErr, err)
	}
	recovered, err := recoverExpiredWorkerJobs(ctx, q, q.reads, ids)
	return append(canceled, recovered...), errors.Join(cancelErr, err)
}

var _ WorkerQueue = (*SQLQueue)(nil)
