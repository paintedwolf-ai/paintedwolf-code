package workerruntime

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// settlementOperation names a settlement to the checks that tool calls pass too.
const settlementOperation = "settlement"

func (r *Runtime) checkSettlementAdmission(ctx context.Context, req worker.SettlementAdmissionRequest) (wire.WorkerRoundNextRefused, error) {
	if r.deps.Sessions != nil && r.deps.Sessions.Manager != nil && r.deps.Sessions.Manager.Submissions != nil &&
		r.deps.Sessions.Manager.Submissions.Spend != nil && strings.TrimSpace(req.ChildSessionID) != "" {
		sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, req.ChildSessionID)
		if err != nil {
			return "", err
		}
		st, err := r.deps.Sessions.Manager.Submissions.Spend.State(ctx, req.ChildSessionID, sess)
		if err != nil {
			return "", err
		}
		if st.Reached {
			return wire.WorkerRoundNextRefusedSpendLimit, nil
		}
	}
	if r.Plan == nil || r.Records == nil {
		return "", nil
	}
	actor := workerrecords.Actor{
		SessionID:   req.ParentSessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: req.ParentSessionID,
	}
	w, err := r.Records.Worker(ctx, actor, req.WorkerID)
	if err != nil {
		return "", err
	}
	refused, err := r.coordinationRefusal(ctx, req, w)
	if err != nil || refused != "" {
		return refused, err
	}
	outcome, err := r.Plan.CheckRoundAdmission(ctx, workerplan.RoundAdmissionRequest{
		Actor:      actor,
		Tool:       settlementOperation,
		ProjectID:  req.ProjectID,
		Worker:     w,
		ScopeMode:  req.ScopeMode,
		WritePaths: req.WritePaths,
	})
	if err != nil {
		return "", err
	}
	return outcome.Refused, nil
}

// coordinationRefusal asks the check an instruction passes: the next round of a
// finished worker is a round like any other.
func (r *Runtime) coordinationRefusal(ctx context.Context, req worker.SettlementAdmissionRequest, w workerrecords.Worker) (wire.WorkerRoundNextRefused, error) {
	callerProfile, err := r.Topology.CallerProfile(ctx, req.ParentSessionID)
	if err != nil {
		return "", err
	}
	err = r.Topology.CoordinationGate.CheckInstruct(ctx, workeradmission.CoordinationInstructInput{
		Tool:          settlementOperation,
		ProjectID:     req.ProjectID,
		SessionID:     req.ParentSessionID,
		RootSessionID: req.ParentSessionID,
		CallerProfile: callerProfile,
		Worker:        w.Name,
		AgentType:     w.AgentType,
	})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) {
		return "", err
	}
	switch reject.Code {
	case policycode.CoordinationRecordsDenied:
		return wire.WorkerRoundNextRefusedCoordinationDenied, nil
	case policycode.CoordinationRecordsProfileRequired:
		return wire.WorkerRoundNextRefusedCoordinationProfileRequired, nil
	default:
		return "", err
	}
}
