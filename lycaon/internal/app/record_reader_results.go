package app

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/resultdecisions"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// appResultSource answers for results what the landing itself goes by.
type appResultSource struct {
	merge   *worker.MergeService
	results *workerops.Service
	stored  *resultdecisions.Store
}

func (s appResultSource) Changes(ctx context.Context, sessionID, overlayID string) (api.WorkerMergeResult, error) {
	out, err := worker.PreviewResult(ctx, s.merge, s.results, sessionID, overlayID)
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return out, refusedRead{reject}
	}
	return out, err
}

// refusedRead gives a statement that reads the changes of a result the refusal
// that a landing of it would get.
type refusedRead struct{ *toolrejection.ToolReject }

var _ recordrelations.CodedError = refusedRead{}

func (r refusedRead) RejectCode() policycode.Code { return r.Code }

func (r refusedRead) RejectData() map[string]any {
	data := map[string]any{"database_relation": string(recordrelations.ResultChanges)}
	maps.Copy(data, r.Data)
	return data
}

func (s appResultSource) DecideWith(ctx context.Context, sessionID string, w workerrecords.Worker, rounds []workerrecords.Round) (map[string][]recordrelations.Name, error) {
	actor := workerrecords.Actor{SessionID: sessionID, Role: workerrecords.RoleCoordinator, PrincipalID: sessionID}
	operations, err := s.results.ResultOps(ctx, actor, w, rounds)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]recordrelations.Name, len(operations))
	for id, ops := range operations {
		out[id] = []recordrelations.Name{}
		for _, op := range ops {
			switch op {
			case workerstate.OpPromote:
				out[id] = append(out[id], recordrelations.Landings)
			case workerstate.OpReject:
				out[id] = append(out[id], recordrelations.Rejections)
			case workerstate.OpShelve:
				out[id] = append(out[id], recordrelations.Shelvings)
			default:
			}
		}
	}
	return out, nil
}

func (s appResultSource) Decisions(ctx context.Context, sessionID string, relation resultdecisions.Relation) ([]resultdecisions.Decision, error) {
	return s.stored.List(ctx, sessionID, relation)
}
