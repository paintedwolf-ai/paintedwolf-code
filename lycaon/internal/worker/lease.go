package worker

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/lifecycle"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/pkg/api"
)

const workerInterruptedError = "worker was interrupted before its result was recorded"

var ErrClaimLost = fmt.Errorf("worker claim lost")

// heldClaims are the claims this engine works under. A store has one engine at
// a time, so a recorded claim that is not held belongs to an earlier engine, or
// to an execution that ended without recording a result.
type heldClaims struct {
	mu     sync.Mutex
	tokens map[string]struct{}
}

func (h *heldClaims) hold(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.tokens == nil {
		h.tokens = make(map[string]struct{})
	}
	h.tokens[token] = struct{}{}
}

func (h *heldClaims) letGo(token string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.tokens, token)
}

func (h *heldClaims) holds(token string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, held := h.tokens[token]
	return held
}

// ClaimCurrent reports whether a running job is still worked on under this claim.
func (s *SQLStore) ClaimCurrent(ctx context.Context, jobID, claimToken string) (bool, error) {
	n, err := s.queries.CountCurrentWorkerClaims(ctx, db.CountCurrentWorkerClaimsParams{
		ID: jobID, ClaimToken: db.NullString(claimToken),
	})
	return n == 1, err
}

// Recovery uses ordinary queue transitions, including session admission. A damaged job fails
// with its damage as the reason: no later attempt reads it whole.
func recoverUnheldWorkerJobs(ctx context.Context, queue WorkerQueue, claims []db.ListRunningWorkerClaimsRow) ([]api.WorkerTask, error) {
	var recovered []api.WorkerTask
	var errs []error
	for _, claim := range claims {
		id := claim.ID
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
		if !ok || task.Status != api.WorkerStatusRunning || canceled || task.ClaimToken != claim.ClaimToken.String {
			continue
		}
		var won bool
		if damage != nil {
			won, err = queue.Fail(ctx, task, fmt.Errorf("%s: %w", workerInterruptedError, damage))
		} else {
			won, _, err = settleFailedClaim(ctx, queue, task, errors.New(workerInterruptedError))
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
	stopped, err := q.store.queries.ListWorkerCancellationsToSettle(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(stopped))
	for _, job := range stopped {
		if !q.store.claims.holds(job.ClaimToken.String) {
			ids = append(ids, job.ID)
		}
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

func (q *SQLQueue) ClaimCurrent(ctx context.Context, jobID, claimToken string) (bool, error) {
	return q.store.ClaimCurrent(ctx, jobID, claimToken)
}

func (q *SQLQueue) LetGo(claimToken string) {
	q.store.claims.letGo(claimToken)
}

// RecoverUnheldClaims tears down workspaces for terminal recoveries.
func (q *SQLQueue) RecoverUnheldClaims(ctx context.Context) ([]api.WorkerTask, error) {
	canceled, cancelErr := q.recoverCancellations(ctx)
	running, err := q.store.queries.ListRunningWorkerClaims(ctx)
	if err != nil {
		return canceled, errors.Join(cancelErr, err)
	}
	unheld := running[:0]
	for _, claim := range running {
		if claim.ClaimToken.Valid && !q.store.claims.holds(claim.ClaimToken.String) {
			unheld = append(unheld, claim)
		}
	}
	recovered, err := recoverUnheldWorkerJobs(ctx, q, unheld)
	return append(canceled, recovered...), errors.Join(cancelErr, err)
}

var _ WorkerQueue = (*SQLQueue)(nil)
