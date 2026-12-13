package toolexecution

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *Boundary) preflightWriteRoot(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	if !tc.Invocation.Contract.Supports(toolcontract.CapabilityWriteRoot) {
		return nil
	}
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if request == nil {
		return nil
	}
	for _, root := range request.WriteRoots {
		if err := e.preflightWriteRootPath(ctx, tool, args, tc, root); err != nil {
			return err
		}
	}
	return nil
}

func (e *Boundary) preflightWriteRootPath(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, root string) error {
	if _, policy := confine.AgentPolicyPath(root, tools.ConfineRootsForAction(*tc)...); policy {
		if tc.Invocation.Contract.Owner == toolcontract.OwnerTerminals {
			return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{Code: policycode.PolicyWriteRequiresCommand, Data: map[string]any{"path": root}})
		}
		return e.preparePolicyWrite(tc, root)
	}
	return e.reviewWriteRoot(ctx, tool, args, tc, root)
}

type redirectReviewExecutionKey struct{}
type redirectReviewSubjectKey struct{}

// RedirectReviewExecution identifies the reached output effect for this review.
func RedirectReviewExecution(ctx context.Context) string {
	execution, _ := ctx.Value(redirectReviewExecutionKey{}).(string)
	return execution
}

// RedirectReviewSubject returns the pathgrant.Subject for an output redirect review.
func RedirectReviewSubject(ctx context.Context) (pathgrant.Subject, bool) {
	subject, ok := ctx.Value(redirectReviewSubjectKey{}).(pathgrant.Subject)
	return subject, ok
}

// ReviewRedirectRoot reviews the destination before its producer starts.
func (e *Boundary) ReviewRedirectRoot(ctx context.Context, tc tools.ToolContext, executionID, operator string, subject pathgrant.Subject) (tools.ToolContext, error) {
	if e.redirectGranted(ctx, &tc, subject.Path) {
		return tc, nil
	}
	ctx = context.WithValue(ctx, redirectReviewExecutionKey{}, executionID)
	ctx = context.WithValue(ctx, redirectReviewSubjectKey{}, subject)
	args := map[string]any{"command": operator + " " + subject.Path}
	if err := e.reviewWriteRoot(ctx, "command", args, &tc, subject.Path); err != nil {
		return tc, err
	}
	e.redirectGranted(ctx, &tc, subject.Path)
	return tc, nil
}

// redirectGranted carries the gate's current path grants into tc, so the spawn
// confines to the same grants review saw, and reports whether they already let
// the redirect write path.
func (e *Boundary) redirectGranted(ctx context.Context, tc *tools.ToolContext, path string) bool {
	if e != nil && e.pathGrantsSource != nil {
		tc.Files.PathGrants = e.pathGrants(*tc)
	}
	req := e.actionConfineRequest(ctx, *tc)
	tc.Files.GrantedWriteRoots = req.GrantedWriteRoots
	if confine.PathWithinRoots(path, req.GrantedWriteRoots) {
		return true
	}
	for _, file := range req.GrantedWriteFiles {
		if confine.PathEqual(path, file) {
			return true
		}
	}
	for _, grant := range req.ProtectedWriteGrants {
		if !grant.Subtree && confine.PathEqual(path, grant.ResolvedPath) {
			return true
		}
	}
	return false
}

func (e *Boundary) reviewWriteRoot(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, root string) error {
	if e.writeRootPreflight == nil {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable,
			Data: map[string]any{"reason": "write-root approval is not configured"},
		})
	}
	res, err := e.writeRootPreflight(ctx, tool, args, *tc, root)
	if err != nil {
		return e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, err)
	}
	if !res.Authorized {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args,
			pathPreflightReject(tool, args, *tc, "write_root", root, policycode.SandboxWriteRootDenied, res))
	}
	if res.ControlPlanePermit != nil {
		tc.Files.ControlPlanePermits = append(slices.Clone(tc.Files.ControlPlanePermits), res.ControlPlanePermit)
	}
	tc.Files.ApprovedFileAccess = append(slices.Clone(tc.Files.ApprovedFileAccess), res.FileAccess...)
	return nil
}

func approvalRuleDeniedReject(tool, profileID, path, cmd string, rules []hitl.ApprovalRuleMatch) *toolrejection.ToolReject {
	data := denyRejectData(platform.PolicyContext{ToolName: tool, ProfileID: profileID}, &hitl.ApprovalResult{DenySubject: path, MatchedRules: rules})
	if _, ruleCommand := data["command"]; !ruleCommand && cmd != "" {
		data["command"] = cmd
	}
	return &toolrejection.ToolReject{
		Code:         policycode.ApprovalRuleDenied,
		Data:         data,
		FailureClass: api.FailureClassPolicyRejection,
	}
}

func pathPreflightReject(
	tool string,
	args map[string]any,
	tc tools.ToolContext,
	capability string, path string, deniedCode policycode.Code,
	res PathPreflightResult,
) *toolrejection.ToolReject {
	switch res.DenialCause {
	case isolation.PathDenialApprovalRule:
		return approvalRuleDeniedReject(tool, tc.Identity.Agent, path, commandsurface.PrimaryCommandLine(args, nil), res.DeniedRules)
	case isolation.PathDenialControlPlanePolicy:
		return &toolrejection.ToolReject{
			Code: policycode.SandboxControlPlaneDenied,
			Data: map[string]any{"path": path, "capability": capability},
		}
	case isolation.PathDenialPathTooLong:
		return &toolrejection.ToolReject{
			Code: policycode.SandboxPathTooLong,
			Data: map[string]any{"path": path, "capability": capability},
		}
	case isolation.PathDenialUserDeclined, isolation.PathDenialPriorUserDeclined, isolation.PathDenialNonHumanRejected:
		reject := approvalRefusalReject(deniedCode, res.DenialCause, res.ApprovalResolvedBy, res.UserGuidance)
		reject.Data["path"] = path
		return reject
	default:
		return &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable,
			Data: map[string]any{"path": path, "reason": "approval did not install authority"},
		}
	}
}
