package questionrelations

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
)

// Reasons a dependency requirement is not met.
const (
	DependencyRunning          = "prerequisite_running"
	DependencyFailed           = "prerequisite_failed"
	DependencyNoResult         = "no_result"
	DependencyEvaluationFailed = "evaluation_failed"
)

// readDependencyRequirements computes one row per declared (waiting worker,
// prerequisite) pair. A coordinator sees its workers' rows and a worker its own.
func readDependencyRequirements(ctx context.Context, rc ReaderContext, sessionID, idFilter string) ([]recordrelations.RequirementsRow, error) {
	declared, err := workerrecords.ReadDeclaredPrerequisitesTx(ctx, rc.Tx, sessionID, rc.isWorker())
	if err != nil || len(declared) == 0 {
		return nil, err
	}
	producers, err := workerrecords.ReadProducerResultsTx(ctx, rc.Tx, declared)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// The declarations are known and their producers are not: every row is
		// unknown rather than absent.
		producers = nil
	}
	out := make([]recordrelations.RequirementsRow, 0, len(declared))
	for _, p := range declared {
		id := "dependency:" + p.WaitingJobID + ":" + p.ProducerJobID
		if idFilter != "" && idFilter != id {
			continue
		}
		producer, found := producers[p]
		state, reason := dependencyState(producer, found, p.Base)
		out = append(out, recordrelations.RequirementsRow{
			Id: id, Kind: "dependency", Subject: optString(p.WaitingJobID), Target: optString(p.ProducerJobID),
			State: string(state), Reason: optString(reason),
		})
	}
	return out, nil
}

// dependencyState judges a prerequisite by its producer's outcome. A base must
// also have left changes to start from.
func dependencyState(producer workerrecords.WorkerResultRow, found, base bool) (RequirementState, string) {
	if !found {
		return ReqUnknown, DependencyEvaluationFailed
	}
	mapped, err := MapWorkerStatus(producer.SummaryStatus)
	switch {
	case err != nil:
		return ReqUnknown, DependencyEvaluationFailed
	case mapped.State != TaskDone:
		return ReqOpen, DependencyRunning
	case mapped.Outcome != OutcomeSucceeded:
		return ReqBlocked, DependencyFailed
	case base && producer.ResultRef == "":
		return ReqBlocked, DependencyNoResult
	}
	return ReqMet, ""
}
