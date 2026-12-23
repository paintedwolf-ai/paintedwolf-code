package questionrelations

import (
	"context"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Reasons a dependency requirement is not met.
const (
	DependencyRunning          = "prerequisite_running"
	DependencyUnlanded         = "prerequisite_unlanded"
	DependencyFailed           = "prerequisite_failed"
	DependencyRejected         = "prerequisite_rejected"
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
		state, reason := dependencyState(producer, found, p)
		out = append(out, recordrelations.RequirementsRow{
			Id: id, Kind: "dependency", Subject: optString(p.WaitingJobID), Target: optString(p.ProducerJobID),
			State: string(state), Reason: optString(reason),
		})
	}
	return out, nil
}

// dependencyState judges a prerequisite as the host does before it starts the
// waiting job: its producer succeeded and what it wrote has landed. A base must
// instead have left changes to start from. Once the waiting job has started,
// what its producer does next no longer matters to it.
func dependencyState(producer workerrecords.WorkerResultRow, found bool, p workerrecords.DeclaredPrerequisite) (RequirementState, string) {
	if p.Started && !p.Base {
		return ReqMet, ""
	}
	if !found {
		return ReqUnknown, DependencyEvaluationFailed
	}
	if producer.OutputReady && !p.Base {
		return ReqMet, ""
	}
	mapped, err := MapWorkerStatus(producer.SummaryStatus)
	switch {
	case err != nil:
		return ReqUnknown, DependencyEvaluationFailed
	case mapped.State != TaskDone:
		return ReqOpen, DependencyRunning
	case mapped.Outcome != OutcomeSucceeded:
		return ReqBlocked, DependencyFailed
	case p.Base && producer.ResultRef == "":
		return ReqBlocked, DependencyNoResult
	case p.Base:
		return ReqMet, ""
	}
	switch api.WorkerMergeStatus(producer.MergeStatus) {
	case api.WorkerMergeStatusRejected, api.WorkerMergeStatusOrphaned:
		return ReqBlocked, DependencyRejected
	case api.WorkerMergeStatusAborted:
		return ReqBlocked, DependencyNoResult
	case api.WorkerMergeStatusPending, api.WorkerMergeStatusApplying, api.WorkerMergeStatusRebasing, api.WorkerMergeStatusMerged:
	}
	return ReqOpen, DependencyUnlanded
}
