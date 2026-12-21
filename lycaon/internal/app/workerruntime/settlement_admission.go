package workerruntime

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
)

func (r *Runtime) checkSettlementAdmission(ctx context.Context, req worker.SettlementAdmissionRequest) (workerstate.NextRefusal, error) {
	if r.deps.Sessions != nil && r.deps.Sessions.Manager != nil && r.deps.Sessions.Manager.Submissions != nil &&
		r.deps.Sessions.Manager.Submissions.Spend != nil && strings.TrimSpace(req.ChildSessionID) != "" {
		sess, err := r.deps.Storage.Sessions.Sessions.Get(ctx, req.ChildSessionID)
		if err != nil {
			return workerstate.RefusalNone, err
		}
		st, err := r.deps.Sessions.Manager.Submissions.Spend.State(ctx, req.ChildSessionID, sess)
		if err != nil {
			return workerstate.RefusalNone, err
		}
		if st.Reached {
			return workerstate.RefusalSpendLimit, nil
		}
	}
	if r.Plan == nil || r.Records == nil {
		return workerstate.RefusalNone, nil
	}
	actor := workerrecords.Actor{
		SessionID:   req.ParentSessionID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: req.ParentSessionID,
	}
	w, err := r.Records.Worker(ctx, actor, req.WorkerID)
	if err != nil {
		return workerstate.RefusalNone, err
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
		return workerstate.RefusalNone, nil
	}
	return classifyAdmissionRefusal(err)
}

func classifyAdmissionRefusal(err error) (workerstate.NextRefusal, error) {
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		return workerstate.RefusalNone, err
	}
	reason, _ := reject.Data["reason"].(string)
	switch reason {
	case "blueprint_not_found", "plan_not_approved", "implement_workflow_not_ready":
		return workerstate.RefusalApprovalWithdrawn, nil
	case "workflow_run_not_runnable":
		return workerstate.RefusalWorkflowStopped, nil
	case "blueprint_write_path_overlap":
		return workerstate.RefusalWriteOverlap, nil
	default:
		return workerstate.RefusalNone, err
	}
}
