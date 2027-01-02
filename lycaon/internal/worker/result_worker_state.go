package worker

import (
	"context"

	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type stoppedWorkerReader interface {
	WorkerStoppedWithWorkLeft(ctx context.Context, actor workerrecords.Actor, resultID string) (string, bool, error)
}

// resultWorkerState reads the state a reply adds once its action on a result is recorded, so a failed
// read is stated and does not turn the recorded action into an error.
func resultWorkerState(ctx context.Context, reader stoppedWorkerReader, actor workerrecords.Actor, resultID string) api.ResultWorkerState {
	name, stopped, err := reader.WorkerStoppedWithWorkLeft(ctx, actor, resultID)
	if err != nil {
		workerWorkspaceLog.Warn("worker state of an accounted result is unavailable", "result_id", resultID, "error", err)
		return api.ResultWorkerState{WorkerStateUnavailable: true}
	}
	if !stopped {
		return api.ResultWorkerState{}
	}
	return api.ResultWorkerState{Worker: name, WorkerStoppedWithWorkLeft: true}
}

func stringArg(raw any) string {
	s, _ := raw.(string)
	return s
}
