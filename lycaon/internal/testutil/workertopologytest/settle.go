package workertopologytest

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// DispatchAndSettle drives a topology job through an isolated fixture queue.
func DispatchAndSettle(ctx context.Context, topology orchestration.TopologyWorkers, queue worker.WorkerQueue, tasks worker.WorkerTasks, batchID, unitID string, result api.WorkerResult) (*orchestration.TopologyUnit, error) {
	return DispatchAndSettleInWorkspace(ctx, topology, queue, tasks, batchID, unitID, nil, result)
}

// DispatchAndSettleInWorkspace drives a topology job with an explicit workspace
// binding through an isolated fixture queue.
func DispatchAndSettleInWorkspace(ctx context.Context, topology orchestration.TopologyWorkers, queue worker.WorkerQueue, tasks worker.WorkerTasks, batchID, unitID string, binding *workspace.Binding, result api.WorkerResult) (*orchestration.TopologyUnit, error) {
	unit, err := topology.DispatchUnit(ctx, batchID, unitID, binding)
	if err != nil {
		return nil, err
	}
	task, ok := tasks.Get(unit.JobID)
	if !ok || task == nil {
		return nil, fmt.Errorf("dispatched job %q missing from fixture queue", unit.JobID)
	}
	claimed, err := queue.ClaimNext(ctx, worker.ClaimRequest{
		ProjectID:       task.ProjectID,
		ClaimedBy:       "topology-fixture",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	if err != nil {
		return nil, err
	}
	if claimed == nil || claimed.ID != unit.JobID {
		return nil, fmt.Errorf("fixture queue did not claim dispatched job %q", unit.JobID)
	}
	var settled bool
	if result.Status == string(api.WorkerSummaryStatusFailed) {
		settled, err = queue.Fail(ctx, claimed, errors.New(result.Summary))
	} else {
		settled, err = queue.Complete(ctx, claimed, result)
	}
	if err != nil {
		return nil, err
	}
	if !settled {
		return nil, fmt.Errorf("fixture queue did not settle job %q", unit.JobID)
	}
	return topology.GetUnit(ctx, batchID, unitID)
}
