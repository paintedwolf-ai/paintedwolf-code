package toolexecution

import (
	"context"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostprocess"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"

	"github.com/lycaon/lycaon/pkg/api"
)

// ProcessReviewer reviews host-resolved process identities before observation or mutation.

func (e *ProcessAuthority) processReviewer(tool string, args map[string]any, tc tools.ToolContext) tools.ProcessReviewer {
	review := func(ctx context.Context, operation string, listed bool) (bool, error) {
		action := e.executionCapabilityAction(ctx, tool, args, tc)
		action.Execution.ProcessAccess = gate.ProcessAccess(operation)
		action.Execution.ExecutionBoundaryDigest = ""
		if tc.ObservesHostProcesses() {
			action.Execution.AuthorizedExecutionCapabilities = append(action.Execution.AuthorizedExecutionCapabilities, string(hitl.ExecutionCapabilityProcessControl))
		}
		if listed {
			action.Execution.AuthorizedExecutionCapabilities = append(action.Execution.AuthorizedExecutionCapabilities, string(hitl.ExecutionCapabilityProcessList))
		}
		action.Execution.ProcessTargets = []hitl.ApprovalTarget{{Kind: api.ApprovalTargetKindProcessInventory, Label: hitl.ProcessListTitle, Details: map[string]any{"args": args}}}
		result, err := e.Approvals.evaluatePreSpawn(ctx, action)
		if err != nil {
			return false, err
		}
		if result == nil {
			return false, &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable}
		}
		if result.Denied {
			return false, e.Approvals.rejectBoundaryPolicyDeny(ctx, tool, args, tc, result)
		}
		if result.Required() {
			err := e.awaitExecutionCapability(ctx, action, tc, result)
			return err == nil, err
		}
		return false, ctx.Err()
	}
	return func(ctx context.Context, operation string, _ []hostprocess.Process) error {
		return tc.Execution.HostListing.Review(ctx, func(listed bool) (bool, error) {
			return review(ctx, operation, listed)
		})
	}
}
