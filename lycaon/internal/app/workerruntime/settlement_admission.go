package workerruntime

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (r *Runtime) checkSettlementAdmission(ctx context.Context, req worker.SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
	if r.deps.Sessions != nil && r.deps.Sessions.Manager != nil && r.deps.Sessions.Manager.Submissions != nil &&
		r.deps.Sessions.Manager.Submissions.Spend != nil && strings.TrimSpace(req.ChildSessionID) != "" {
		sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, req.ChildSessionID)
		if err != nil {
			return workerstate.NextRefusal{}, err
		}
		st, err := r.deps.Sessions.Manager.Submissions.Spend.State(ctx, req.ChildSessionID, sess)
		if err != nil {
			return workerstate.NextRefusal{}, err
		}
		if st.Reached {
			return workerstate.NextRefusal{Reason: wire.WorkerRoundNextRefusedSpendLimit}, nil
		}
	}
	if r.Plan == nil || r.Records == nil {
		return workerstate.NextRefusal{}, nil
	}
	actor := workerrecords.Actor{
		SessionID:   req.ParentSessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: req.ParentSessionID,
	}
	w, err := r.Records.Worker(ctx, actor, req.WorkerID)
	if err != nil {
		return workerstate.NextRefusal{}, err
	}
	if err := r.Topology.Coordination.Check(ctx, req.ParentSessionID, "", w.AgentType); err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil && reject.Code == policycode.CoordinationRecordsProfileRequired {
			reason := wire.WorkerRoundNextRefusedCoordinationProfileRequired
			return workerstate.NextRefusal{
				Reason: reason,
				Detail: workerstate.NextRefusedDetailFromReject(reason, reject.Data),
			}, nil
		}
		return workerstate.NextRefusal{}, err
	}
	outcome, err := r.Plan.CheckRoundAdmission(ctx, workerplan.RoundAdmissionRequest{
		Actor:      actor,
		Tool:       "settlement",
		ProjectID:  req.ProjectID,
		Worker:     w,
		ScopeMode:  req.ScopeMode,
		WritePaths: req.WritePaths,
	})
	if err != nil {
		return workerstate.NextRefusal{}, err
	}
	if outcome.Refused == "" {
		return workerstate.NextRefusal{}, nil
	}
	var data map[string]any
	if outcome.Reject != nil {
		data = outcome.Reject.Data
	}
	return workerstate.NextRefusal{
		Reason: outcome.Refused,
		Detail: workerstate.NextRefusedDetailFromReject(outcome.Refused, data),
	}, nil
}
