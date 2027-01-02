package worker

import (
	"cmp"
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func coordinatorActor(tctx tools.ToolContext) workerrecords.Actor {
	return sessionCoordinator(tctx.Identity.SessionID)
}

func sessionCoordinator(sessionID string) workerrecords.Actor {
	id := strings.TrimSpace(sessionID)
	return workerrecords.Actor{SessionID: id, Role: workerrecords.RoleCoordinator, PrincipalID: id}
}

// instructRefusalCode names the state an instruction cannot reach.
func instructRefusalCode(view workerstate.View) (policycode.Code, bool) {
	if recordDamaged(view) {
		return policycode.InstructWorkerRecovering, true
	}
	switch view.State {
	case api.WorkerStateAsking:
		return policycode.InstructWorkerAsking, true
	case api.WorkerStateWaiting:
		return policycode.InstructWorkerWaiting, true
	case api.WorkerStatePlanned:
		return policycode.InstructWorkerPlanned, true
	case api.WorkerStateRecovering:
		return policycode.InstructWorkerRecovering, true
	case api.WorkerStateClosed:
		return policycode.InstructWorkerClosed, true
	case api.WorkerStateWorking, api.WorkerStateDelivered, api.WorkerStateIdle, api.WorkerStateFailed:
	}
	return policycode.Code{}, false
}

// recordDamaged reports a working round that takes no instruction because its
// record cannot be read.
func recordDamaged(view workerstate.View) bool {
	return view.State == api.WorkerStateWorking && !view.Admits(workerstate.OpInstruct)
}

var agentChangeCodes = map[workerstate.AgentChange]policycode.Code{
	workerstate.AgentChangeSealed:      policycode.InstructWorkerAgentSealed,
	workerstate.AgentChangeBusy:        policycode.InstructWorkerAgentBetweenRounds,
	workerstate.AgentChangeOpenChanges: policycode.InstructWorkerAgentChangesOpen,
}

// ToolRejectFromError maps operation errors to typed rejections. Unmapped errors
// pass through unchanged.
func ToolRejectFromError(ctx context.Context, tool, worker, agent string, err error, handle ...string) error {
	var refusal *workerops.Refusal
	var stale *workerops.StaleRoundError
	var mismatch *workerlane.WorkspaceMismatchError
	switch {
	case errors.As(err, &mismatch):
		status := ""
		if mismatch.Err != nil {
			status = "unavailable"
		}
		return &toolrejection.ToolReject{
			Code: policycode.WorkerLaneWorkspaceMismatch, BeforeEffect: true,
			Data: map[string]any{
				"worker":          worker,
				"root_label":      workerlane.RootLabel(mismatch.LaneRoot),
				"path":            mismatch.LaneRoot.Path,
				"requested_path":  mismatch.RequestedPath,
				"base_overlay_id": mismatch.BaseResultID,
				"root_status":     status,
			},
		}
	case errors.As(err, &stale):
		return &toolrejection.ToolReject{
			Code: policycode.InstructWorkerStaleRound, BeforeEffect: true,
			Data: map[string]any{"tool": tool, "worker": stale.Worker, "reason": string(stale.Reason),
				"expected_round": stale.ExpectedRound, "actual_round": stale.ActualRound,
				"observed_round_ended": stale.ExpectedRound > 0 && stale.ExpectedRound == stale.ActualRound},
		}
	case errors.Is(err, workerrecords.ErrWorkerNotFound):
		return &toolrejection.ToolReject{Code: policycode.WorkerNameUnknown, Data: map[string]any{"tool": tool, "worker": worker}}
	case errors.Is(err, workerrecords.ErrResultNotFound):
		return &toolrejection.ToolReject{Code: policycode.ResultHandleUnknown, Data: map[string]any{"tool": tool, "overlay_id": firstOf(handle)}}
	case errors.Is(err, workerops.ErrUnknownAgent):
		var allowed []string
		if ctx != nil {
			allowed = toolpolicy.StartableAgents(ctx)
		}
		return &toolrejection.ToolReject{
			Code: policycode.WorkerTypeUnavailable,
			Data: map[string]any{"agent_type": agent, "reason": "unknown_agent_type", "workflow_allowed_agents": allowed},
		}
	case errors.Is(err, workerops.ErrNoChanges):
		return &toolrejection.ToolReject{Code: policycode.ShelveOverlayNoChanges, Data: map[string]any{"overlay_id": firstOf(handle)}}
	case errors.As(err, &refusal):
		ops := refusal.View.Ops
		if refusal.ResultScoped {
			ops = refusal.ResultOps
		}
		data := map[string]any{"tool": tool, "worker": refusal.Worker, "state": string(refusal.View.State), "admitted": admittedOps(ops),
			"overlay_id": cmp.Or(refusal.ChangedResult, firstOf(handle)), "workflow_work_id": refusal.WorkflowWorkID}
		if refusal.ResultScoped {
			data["change_action"] = string(refusal.Op)
			data["result_change"] = string(refusal.ResultFacts.Change)
			data["later_round_unsettled"] = refusal.ResultFacts.LaterRoundUnsettled
			data["promotion_in_flight"] = refusal.ResultFacts.PromotionInFlight
		}
		if refusal.View.Reason != workerstate.ReasonNone {
			data["reason"] = string(refusal.View.Reason)
		}
		if refusal.View.State == api.WorkerStateWaiting {
			data["worker_run_paused"] = refusal.View.Reason == workerstate.ReasonRunPaused
		}
		if refusal.View.State == api.WorkerStateRecovering || recordDamaged(refusal.View) {
			data["worker_workspace_unreadable"] = refusal.Recovery == workerstate.RecordUnavailable
			data["worker_instructions_unreadable"] = refusal.View.Reason == workerstate.ReasonUnreadable
			data["worker_result_unreadable"] = refusal.View.Reason == workerstate.ReasonResultUnread
			data["worker_round_unreadable"] = refusal.View.Reason == workerstate.ReasonRoundUnread
			data["unaccounted_handles"] = refusal.ClearableResults
			data["worker_cancels_round"] = refusal.View.Admits(workerstate.OpCancel)
		}
		switch refusal.Op {
		case workerstate.OpCancel:
			return &toolrejection.ToolReject{Code: policycode.WorkerCancelNotRunning, Data: data}
		case workerstate.OpAnswer:
			return &toolrejection.ToolReject{Code: policycode.DecisionNotFound, Data: data}
		case workerstate.OpPreview, workerstate.OpPromote, workerstate.OpReject, workerstate.OpShelve:
			return &toolrejection.ToolReject{Code: policycode.ResultChangesNotAdmitted, Data: data}
		default:
		}
		if code, ok := agentChangeCodes[refusal.AgentChange]; ok {
			return &toolrejection.ToolReject{Code: code, Data: data}
		}
		if code, ok := instructRefusalCode(refusal.View); ok {
			return &toolrejection.ToolReject{Code: code, Data: data}
		}
	}
	return runstate.RefuseToolCall(tool, err)
}

func admittedOps(ops []workerstate.Operation) []string {
	out := make([]string, 0, len(ops))
	for _, op := range ops {
		out = append(out, string(op))
	}
	return out
}

func firstOf(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}
