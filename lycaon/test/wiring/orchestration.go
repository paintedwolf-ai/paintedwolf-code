package wiring

import (
	"context"
	"sync"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type autoCompleteTopologyWorkers struct {
	orchestration.TopologyWorkers
	queue worker.WorkerQueue
	tasks worker.WorkerTasks
	mu    sync.Mutex
}

func (a *autoCompleteTopologyWorkers) DispatchUnit(ctx context.Context, batchID, unitID string) (*orchestration.TopologyUnit, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	unit, err := a.GetUnit(ctx, batchID, unitID)
	if err != nil {
		return nil, err
	}
	return workertopologytest.DispatchAndSettle(ctx, a.TopologyWorkers, a.queue, a.tasks, batchID, unitID, wire.WorkerResult{
		Status:  "complete",
		Summary: unit.WorkID + " done",
	})
}
