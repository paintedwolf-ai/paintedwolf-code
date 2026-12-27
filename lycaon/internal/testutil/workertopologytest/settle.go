package workertopologytest

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

type pendingSettlement struct {
	result  api.WorkerResult
	claimed bool
	done    chan error
}

type queueSettler struct {
	mu      sync.Mutex
	active  int
	pending map[string]*pendingSettlement
}

var (
	settlersMu sync.Mutex
	settlers   = map[worker.WorkerQueue]*queueSettler{}
)

func acquireQueueSettler(queue worker.WorkerQueue) *queueSettler {
	settlersMu.Lock()
	defer settlersMu.Unlock()
	s, ok := settlers[queue]
	if !ok {
		s = &queueSettler{pending: map[string]*pendingSettlement{}}
		settlers[queue] = s
	}
	s.active++
	return s
}

func releaseQueueSettler(queue worker.WorkerQueue, s *queueSettler) {
	settlersMu.Lock()
	defer settlersMu.Unlock()
	s.active--
	if s.active == 0 && len(s.pending) == 0 {
		delete(settlers, queue)
	}
}

// DispatchAndSettle drives a topology job through an isolated fixture queue.
// Concurrent calls against the same queue settle whichever dispatched job
// ClaimNext returns by its job ID and deliver the result to that caller.
func DispatchAndSettle(ctx context.Context, topology orchestration.TopologyWorkers, queue worker.WorkerQueue, tasks worker.WorkerTasks, batchID, unitID string, result api.WorkerResult) (*orchestration.TopologyUnit, error) {
	s := acquireQueueSettler(queue)
	defer releaseQueueSettler(queue, s)

	entry := &pendingSettlement{
		result: result,
		done:   make(chan error, 1),
	}

	s.mu.Lock()
	unit, err := topology.DispatchUnit(ctx, batchID, unitID)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	task, ok := tasks.Get(unit.JobID)
	if !ok || task == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("dispatched job %q missing from fixture queue", unit.JobID)
	}
	s.pending[unit.JobID] = entry
	s.mu.Unlock()

	for {
		s.mu.Lock()
		if entry.claimed {
			s.mu.Unlock()
			select {
			case err := <-entry.done:
				if err != nil {
					return nil, err
				}
				return topology.GetUnit(ctx, batchID, unitID)
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{
			ProjectID:       task.ProjectID,
			ClaimedBy:       "topology-fixture",
			ExecutionTarget: api.ExecutionTargetLocal,
		})
		if err != nil {
			if !entry.claimed {
				delete(s.pending, unit.JobID)
			}
			s.mu.Unlock()
			return nil, err
		}
		if claimed == nil {
			if entry.claimed {
				s.mu.Unlock()
				continue
			}
			delete(s.pending, unit.JobID)
			s.mu.Unlock()
			return nil, fmt.Errorf("fixture queue did not claim dispatched job %q", unit.JobID)
		}
		target, ok := s.pending[claimed.ID]
		if !ok {
			if !entry.claimed {
				delete(s.pending, unit.JobID)
			}
			s.mu.Unlock()
			return nil, fmt.Errorf("fixture queue claimed unexpected job %q while settling %q", claimed.ID, unit.JobID)
		}
		target.claimed = true
		delete(s.pending, claimed.ID)
		s.mu.Unlock()

		var settled bool
		var settleErr error
		if target.result.Status == string(api.WorkerSummaryStatusFailed) {
			settled, settleErr = queue.Fail(ctx, claimed, errors.New(target.result.Summary))
		} else {
			settled, settleErr = queue.Complete(ctx, claimed, target.result)
		}
		if settleErr == nil && !settled {
			settleErr = fmt.Errorf("fixture queue did not settle job %q", claimed.ID)
		}
		target.done <- settleErr
		if claimed.ID == unit.JobID {
			if settleErr != nil {
				return nil, settleErr
			}
			return topology.GetUnit(ctx, batchID, unitID)
		}
	}
}
