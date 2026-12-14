package toolexecution

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"

	"github.com/lycaon/lycaon/internal/platform"
)

// ApprovalPlanInvalid reports a malformed host approval plan.

func (e *Approvals) rejectApprovalErr(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	err error,
) error {
	if err == nil {
		return nil
	}
	var reject *toolrejection.ToolReject
	if errors.As(err, &reject) {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
	return err
}

func isolationCheckpointReject(deniedCode policycode.Code, final *hitl.CheckpointResponse) *toolrejection.ToolReject {
	if final == nil {
		return &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, Data: map[string]any{
			"reason": "capability approval returned no decision",
		}}
	}
	if final.Status == hitl.DecisionStatusRejected || final.Status == hitl.DecisionStatusApproved {
		reject := &toolrejection.ToolReject{Code: deniedCode}
		if final.Result != nil {
			toolrejection.AttachUserGuidance(reject, strings.TrimSpace(final.Result.Comments))
		}
		return reject
	}
	return &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, Data: map[string]any{
		"reason": "capability approval ended with status " + string(final.Status),
	}}
}

// checkPolicyDecision requires an installed policy engine to return a non-nil
// decision and validates any blocked refusal before denial audit or rendering.
func (e *Approvals) checkPolicyDecision(
	ctx context.Context,
	eval platform.PolicyContext,
	decision *platform.PolicyDecision,
	tool, profileID string,
	args map[string]any,
) error {
	if decision == nil {
		return &toolprofiles.InvalidPolicyDecisionError{Tool: tool, ProfileID: profileID}
	}
	if decision.Blocked {
		return e.rejectBlockedDecision(ctx, eval, decision, decision.Approval, tool, profileID, args)
	}
	return nil
}

func (e *Approvals) rejectBlockedDecision(
	ctx context.Context,
	eval platform.PolicyContext,
	decision *platform.PolicyDecision,
	approval *hitl.ApprovalResult,
	tool, profileID string,
	args map[string]any,
) error {
	reject, err := toolprofiles.PolicyBlockReject(decision, tool, profileID)
	if err != nil {
		return err
	}
	e.recordToolDenied(ctx, eval, decision, approval)
	return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
}

func (e *Approvals) rejectBoundaryPolicyDeny(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
	approval *hitl.ApprovalResult,
) error {
	eval := platform.PolicyContext{
		ToolName: tool, ProfileID: tc.Identity.Agent, ToolArgs: args,
		ProjectID: tc.Identity.ProjectID, ProjectDir: tc.ActiveRootPath(),
		SessionID: tc.Identity.SessionID, ParentSessionID: tc.Identity.ParentSessionID,
	}
	decision, err := ruleDenyDecision(eval, approval)
	if err != nil {
		return err
	}
	return e.rejectBlockedDecision(ctx, eval, decision, approval, tool, tc.Identity.Agent, args)
}
