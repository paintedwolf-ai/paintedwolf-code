package command

import (
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/writescope"
)

func normalizeOrchestrateProgramReject(tctx tools.ToolContext, reject *toolrejection.ToolReject) *toolrejection.ToolReject {
	if mapped := mapOrchestrateCommandEffectReject(tctx, reject); mapped != nil {
		return mapped
	}
	return reject
}

func normalizeOrchestrateProgramCause(tctx tools.ToolContext, cause error) (*toolrejection.ToolReject, error) {
	reject := toolrejection.AsToolReject(cause)
	if mapped := mapOrchestrateCommandEffectReject(tctx, reject); mapped != nil {
		return mapped, mapped
	}
	return reject, cause
}

func mapOrchestrateCommandEffectReject(tctx tools.ToolContext, reject *toolrejection.ToolReject) *toolrejection.ToolReject {
	if reject == nil || (reject.Code != policycode.CommandEffectNotAllowed && reject.Code != policycode.CoordinatorOrchestrateWriteDenied) {
		return nil
	}
	if !writescope.Orchestrating(tctx.ProfileID(), tctx.Turn.TurnSurfaceID) {
		return nil
	}
	clone := *reject
	clone.Code = policycode.CoordinatorOrchestrateWriteDenied
	clone.Data = maps.Clone(reject.Data)
	if clone.Data == nil {
		clone.Data = map[string]any{}
	}
	clone.Data["profile"] = tctx.ProfileID()
	clone.Data["turn_surface"] = strings.TrimSpace(tctx.Turn.TurnSurfaceID)
	clone.Data["workers_in_flight"] = tctx.Turn.WorkersInFlight
	clone.Data["results_pending"] = tctx.Turn.ResultsPending
	clone.Data["direct_work_returns"] = tctx.Turn.DirectWorkReturns
	return &clone
}
