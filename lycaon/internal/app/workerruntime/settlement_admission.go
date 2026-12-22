package workerruntime

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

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
	err = r.Plan.CheckRoundAdmission(ctx, workerplan.RoundAdmissionRequest{
		Actor:      actor,
		Tool:       "settlement",
		ProjectID:  req.ProjectID,
		Worker:     w,
		ScopeMode:  req.ScopeMode,
		WritePaths: req.WritePaths,
	})
	if err == nil {
		return "", nil
	}
	return classifyAdmissionRefusal(err)
}

func classifyAdmissionRefusal(err error) (wire.WorkerRoundNextRefused, error) {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return "", err
	}
	reason, _ := reject.Data["reason"].(string)
	switch reason {
	case "blueprint_not_found", "plan_not_approved", "implement_workflow_not_ready":
		return wire.WorkerRoundNextRefusedApprovalWithdrawn, nil
	case "workflow_run_not_runnable":
		return wire.WorkerRoundNextRefusedWorkflowStopped, nil
	case "blueprint_write_path_overlap":
		return wire.WorkerRoundNextRefusedWriteOverlap, nil
	default:
		return "", err
	}
}
