package contract

import (
	"testing"

	"github.com/lycaon/lycaon/internal/resultlanding"
	"github.com/lycaon/lycaon/internal/session/decisions/decisionstest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerops"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// registerContractWorkerSurfaceTools registers the coordinator worker tools.
func registerContractWorkerSurfaceTools(t *testing.T, reg *tools.DefaultRegistry) {
	t.Helper()
	ops := &workerops.Service{}
	if err := worker.RegisterWorkerCancelTool(reg, worker.CancelToolDeps{Cancel: &worker.CancelService{}, Workers: ops}); err != nil {
		contractcheck.FailErr(t, "worker.RegisterWorkerCancelTool", err)
	}
	if err := resultlanding.RegisterOverlayTools(reg, resultlanding.OverlayToolDeps{
		Merge:   &resultlanding.MergeService{},
		Results: ops,
	}); err != nil {
		contractcheck.FailErr(t, "resultlanding.RegisterOverlayTools", err)
	}
	if err := worker.RegisterAnswerDecisionTool(reg, worker.AnswerDecisionToolDeps{
		Answer:  answerDecisionService(t),
		Workers: ops,
	}); err != nil {
		contractcheck.FailErr(t, "worker.RegisterAnswerDecisionTool", err)
	}
}

func answerDecisionService(t *testing.T) *worker.AnswerDecisionService {
	queue, tasks := workertest.NewQueue(t, 1, testdbseed.DefaultProjectID)
	return &worker.AnswerDecisionService{Queue: queue, Tasks: tasks, Decisions: decisionstest.New(t)}
}
