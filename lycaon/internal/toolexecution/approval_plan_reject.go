package toolexecution

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/pkg/api"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	if final.Status == api.CheckpointStatusRejected || final.Status == api.CheckpointStatusApproved {
		reject := &toolrejection.ToolReject{Code: deniedCode}
		if final.Result != nil {
			reject = toolrejection.WithUserGuidance(reject, strings.TrimSpace(final.Result.Comments))
		}
		return reject
	}
	return &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, Data: map[string]any{
		"reason": "capability approval ended with status " + string(final.Status),
	}}
}

// reviewedAccessReject refuses access whose review ended without permission. It
// keeps a person's decline apart from a request that ended on its own.
func reviewedAccessReject(deniedCode policycode.Code, final *hitl.CheckpointResponse) *toolrejection.ToolReject {
	if final != nil && final.Status == api.CheckpointStatusRejected && final.ResolvedBy != authzledger.ResolvedByHuman {
		return approvalRefusalReject(deniedCode, isolation.PathDenialNonHumanRejected, final.ResolvedBy, "")
	}
	return isolationCheckpointReject(deniedCode, final)
}

// checkPolicyDecision requires an installed policy engine to return a non-nil
// decision with exactly one invocation disposition (Allowed, Blocked, or
// RequiresApproval) and validates any blocked refusal before denial audit or
// rendering.
func (e *Approvals) checkPolicyDecision(
	ctx context.Context,
	eval platform.PolicyContext,
	decision *platform.PolicyDecision,
) error {
	if !validInvocationPolicyDecision(decision) {
		return &toolprofiles.InvalidPolicyDecisionError{Tool: eval.ToolName, ProfileID: eval.ProfileID}
	}
	if decision.Blocked {
		return e.rejectBlockedDecision(ctx, eval, decision, decision.Approval)
	}
	return nil
}

// checkProgramEntryPolicyDecision validates a program-entry profile decision,
// requiring an explicit Allowed disposition once any block has been handled.
func (e *Approvals) checkProgramEntryPolicyDecision(
	ctx context.Context,
	eval platform.PolicyContext,
	decision *platform.PolicyDecision,
) error {
	if err := e.checkPolicyDecision(ctx, eval, decision); err != nil {
		return err
	}
	if !decision.Allowed {
		return &toolprofiles.InvalidPolicyDecisionError{Tool: eval.ToolName, ProfileID: eval.ProfileID}
	}
	return nil
}

func validInvocationPolicyDecision(decision *platform.PolicyDecision) bool {
	if decision == nil {
		return false
	}
	dispositions := 0
	if decision.Allowed {
		dispositions++
	}
	if decision.Blocked {
		dispositions++
	}
	if decision.RequiresApproval {
		dispositions++
	}
	return dispositions == 1
}

func (e *Approvals) rejectBlockedDecision(
	ctx context.Context,
	eval platform.PolicyContext,
	decision *platform.PolicyDecision,
	approval *hitl.ApprovalResult,
) error {
	reject, err := toolprofiles.PolicyBlockReject(decision, eval.ToolName, eval.ProfileID)
	if err != nil {
		return err
	}
	e.recordToolDenied(ctx, eval, decision, approval)
	reject.BeforeEffect = true
	return e.Rejections.rejectBeforeInvoke(ctx, eval.ToolName, eval.ProfileID, eval.ToolArgs, reject)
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
	return e.rejectBlockedDecision(ctx, eval, decision, approval)
}
