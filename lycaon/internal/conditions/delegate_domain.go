package conditions

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerCycleIdle reports whether no pending/running jobs remain (excluding completingJobID).
type WorkerCycleIdle func(projectID, sessionID, completingJobID string) (bool, error)

// ChildRunStatusReader returns the status of childRunID, empty if not found.
type ChildRunStatusReader func(ctx context.Context, childRunID string) (string, error)

// RegisterDelegateDomain registers delegate + subroutine vocabulary evaluators.
func RegisterDelegateDomain(reg *ConditionRegistry, deps RegistryDeps) error {
	if reg == nil {
		return nil
	}
	for _, entry := range []struct {
		name   string
		fn     ConditionFunc
		active ConditionFunc
	}{
		{name: "recon_or_board_ready", fn: reconOrBoardReady},
		{name: "worker_cycle_ready", fn: workerCycleReady(deps), active: workerCycleActive},
		{name: "topology_report_delivered", fn: func(ec EvalContext) (bool, error) {
			return BoolVar(nestedMap(ec.Vars, "gates"), "topology_report_delivered"), nil
		}},
		{name: "fanout_planned", fn: func(ec EvalContext) (bool, error) {
			if BoolVar(nestedMap(ec.Vars, "gates"), "fanout_planned") {
				return true, nil
			}
			return fanoutPlanStamped(ec), nil
		}},
		{name: "child_run_complete", fn: childRunComplete(deps)},
		{name: "child_run_failed", fn: childRunFailed(deps)},
	} {
		var err error
		if entry.active != nil {
			err = reg.RegisterEventScoped(entry.name, entry.fn, entry.active)
		} else {
			err = reg.Register(entry.name, entry.fn)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// fanoutPlanStamped checks the current phase's stamped plan independently of peer phases.
func fanoutPlanStamped(ec EvalContext) bool {
	phase := strings.TrimSpace(ec.Phase)
	if phase == "" {
		return false
	}
	_, ok := nestedMap(ec.Vars, "fanout_plans")[phase]
	return ok
}

func workerCycleActive(ec EvalContext) (bool, error) {
	return BoolVar(nestedMap(ec.Vars, "worker_cycle"), "evaluating"), nil
}

func reconOrBoardReady(ec EvalContext) (bool, error) {
	board := nestedMap(ec.Vars, "board")
	return BoolVar(board, "orient_ready") || stringVar(board, "inject_key") != "", nil
}

func workerCycleReady(deps RegistryDeps) ConditionFunc {
	return func(ec EvalContext) (bool, error) {
		wc := nestedMap(ec.Vars, "worker_cycle")
		if !BoolVar(wc, "evaluating") {
			return false, nil
		}
		if fanoutPlanStamped(ec) {
			if !BoolVar(ec.Vars, "fanout_settled") {
				return false, nil
			}
		} else if !api.WorkerSummaryStatus(stringVar(wc, "summary_status")).IsSucceeded() {
			return false, nil
		}
		if deps.WorkerCycleIdle != nil {
			idle, err := deps.WorkerCycleIdle(ec.ProjectID, ec.SessionID, stringVar(wc, "completing_job_id"))
			if err != nil {
				return false, err
			}
			if !idle {
				return false, nil
			}
		}
		return true, nil
	}
}

func childRunComplete(deps RegistryDeps) ConditionFunc {
	return func(ec EvalContext) (bool, error) {
		status, err := childRunStatusFromContext(ec, deps)
		return status == api.WorkflowRunStatusComplete, err
	}
}

func childRunFailed(deps RegistryDeps) ConditionFunc {
	return func(ec EvalContext) (bool, error) {
		status, err := childRunStatusFromContext(ec, deps)
		if err != nil {
			return false, err
		}
		switch status {
		case "", api.WorkflowRunStatusRunning, api.WorkflowRunStatusPaused, api.WorkflowRunStatusPausedOnChild,
			api.WorkflowRunStatusComplete, api.WorkflowRunStatusInterrupted:
			return false, nil
		case api.WorkflowRunStatusFailed, api.WorkflowRunStatusCanceled:
			return true, nil
		default:
			return false, fmt.Errorf("child run has undeclared status %q", status)
		}
	}
}

func childRunStatusFromContext(ec EvalContext, deps RegistryDeps) (api.WorkflowRunStatus, error) {
	if stamped := strings.TrimSpace(stringVar(nestedMap(ec.Vars, "child_run"), "status")); stamped != "" {
		return api.WorkflowRunStatus(stamped), nil
	}
	childID := strings.TrimSpace(stringVar(nestedMap(ec.Vars, "child_run"), "id"))
	if deps.ChildRunStatus == nil || childID == "" {
		return "", nil
	}
	status, err := deps.ChildRunStatus(ec.Ctx, childID)
	return api.WorkflowRunStatus(strings.TrimSpace(status)), err
}
