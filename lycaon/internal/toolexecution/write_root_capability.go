package toolexecution

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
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
		dirHint := slices.Contains(request.DirectoryWriteRoots, root)
		subject, err := e.preflightWriteRootTarget(ctx, tool, args, tc, root, dirHint)
		if err != nil {
			return err
		}
		if subject != nil {
			appendExplicitWriteTarget(tc, tools.ExplicitWriteTarget{
				Path:      canonicalExplicitTargetPath(subject.Path),
				ExactFile: !subject.Folder,
			})
		}
	}
	return nil
}

func (e *Boundary) preflightWriteRootPath(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, root string) error {
	_, err := e.preflightWriteRootTarget(ctx, tool, args, tc, root, false)
	return err
}

func (e *Boundary) preflightWriteRootTarget(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, root string, directoryHint bool) (*pathgrant.Subject, error) {
	if _, policy := confine.AgentPolicyPath(root, tools.ConfineRootsForAction(*tc)...); policy {
		if tc.Invocation.Contract.Owner == "terminals" {
			return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{Code: "POLICY_WRITE_REQUIRES_COMMAND", Data: map[string]any{"path": root}})
		}
		if err := e.preparePolicyWrite(tc, root); err != nil {
			return nil, err
		}
		return &pathgrant.Subject{Path: canonicalExplicitTargetPath(root), Folder: false, Access: pathgrant.AccessWrite}, nil
	}
	res, err := e.reviewWriteRootResult(ctx, tool, args, tc, root)
	if err != nil {
		return nil, err
	}
	if res.ValidatedSubject != nil {
		subject := *res.ValidatedSubject
		return &subject, nil
	}
	// When a synthetic test stub omits ValidatedSubject, derive the subject via
	// the authoritative pathgrant builder without re-stating after review.
	entry := root
	if directoryHint && !strings.HasSuffix(entry, "/") {
		entry += "/"
	}
	if built, buildErr := pathgrant.CapabilityRequestSubject(entry, pathgrant.AccessWrite); buildErr == nil {
		return &built, nil
	}
	return &pathgrant.Subject{Path: canonicalExplicitTargetPath(root), Folder: directoryHint, Access: pathgrant.AccessWrite}, nil
}

func canonicalExplicitTargetPath(rawPath string) string {
	rawPath = strings.TrimSpace(rawPath)
	if rawPath == "" {
		return ""
	}
	if canonical := fspath.CanonicalPath(rawPath); canonical != "" {
		return filepath.Clean(canonical)
	}
	return filepath.Clean(rawPath)
}

func appendExplicitWriteTarget(tc *tools.ToolContext, target tools.ExplicitWriteTarget) {
	if tc == nil || target.Path == "" {
		return
	}
	for _, existing := range tc.Files.ExplicitWriteTargets {
		if confine.PathEqual(existing.Path, target.Path) {
			return
		}
	}
	next := slices.Clone(tc.Files.ExplicitWriteTargets)
	tc.Files.ExplicitWriteTargets = append(next, target)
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
		appendExplicitWriteTarget(&tc, tools.ExplicitWriteTarget{Path: canonicalExplicitTargetPath(subject.Path), ExactFile: true})
		return tc, nil
	}
	ctx = context.WithValue(ctx, redirectReviewExecutionKey{}, executionID)
	ctx = context.WithValue(ctx, redirectReviewSubjectKey{}, subject)
	args := map[string]any{"command": operator + " " + subject.Path}
	if err := e.reviewWriteRoot(ctx, "command", args, &tc, subject.Path); err != nil {
		return tc, err
	}
	e.redirectGranted(ctx, &tc, subject.Path)
	appendExplicitWriteTarget(&tc, tools.ExplicitWriteTarget{Path: canonicalExplicitTargetPath(subject.Path), ExactFile: true})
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
	_, err := e.reviewWriteRootResult(ctx, tool, args, tc, root)
	return err
}

func (e *Boundary) reviewWriteRootResult(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, root string) (PathPreflightResult, error) {
	if e.writeRootPreflight == nil {
		return PathPreflightResult{}, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: isolation.CodeApprovalUnavailable,
			Data: map[string]any{"reason": "write-root approval is not configured"},
		})
	}
	res, err := e.writeRootPreflight(ctx, tool, args, *tc, root)
	if err != nil {
		return PathPreflightResult{}, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, err)
	}
	if !res.Authorized {
		return PathPreflightResult{}, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args,
			pathPreflightReject(tool, args, *tc, "write_root", root, isolation.CodeWriteRootDenied, res))
	}
	if res.ControlPlanePermit != nil {
		tc.Files.ControlPlanePermits = append(slices.Clone(tc.Files.ControlPlanePermits), res.ControlPlanePermit)
	}
	tc.Files.ApprovedFileAccess = append(slices.Clone(tc.Files.ApprovedFileAccess), res.FileAccess...)
	return res, nil
}

func approvalRuleDeniedReject(tool, profileID, path, cmd string, rules []hitl.ApprovalRuleMatch) *toolrejection.ToolReject {
	data := denyRejectData(platform.PolicyContext{ToolName: tool, ProfileID: profileID}, &hitl.ApprovalResult{DenySubject: path, MatchedRules: rules})
	if _, ruleCommand := data["command"]; !ruleCommand && cmd != "" {
		data["command"] = cmd
	}
	return &toolrejection.ToolReject{
		Code:         hitl.CodeApprovalRuleDenied,
		Data:         data,
		FailureClass: api.FailureClassPolicyRejection,
	}
}

func pathPreflightReject(
	tool string,
	args map[string]any,
	tc tools.ToolContext,
	capability, path, deniedCode string,
	res PathPreflightResult,
) *toolrejection.ToolReject {
	switch res.DenialCause {
	case isolation.PathDenialApprovalRule:
		return approvalRuleDeniedReject(tool, tc.Identity.Agent, path, commandsurface.PrimaryCommandLine(args, nil), res.DeniedRules)
	case isolation.PathDenialControlPlanePolicy:
		return &toolrejection.ToolReject{
			Code: isolation.CodeControlPlaneDenied,
			Data: map[string]any{"path": path, "capability": capability},
		}
	case isolation.PathDenialPathTooLong:
		return &toolrejection.ToolReject{
			Code: isolation.CodePathTooLong,
			Data: map[string]any{"path": path, "capability": capability},
		}
	case isolation.PathDenialUserDeclined, isolation.PathDenialPriorUserDeclined, isolation.PathDenialNonHumanRejected:
		reject := approvalRefusalReject(deniedCode, res.DenialCause, res.ApprovalResolvedBy, res.UserGuidance)
		reject.Data["path"] = path
		return reject
	default:
		return &toolrejection.ToolReject{
			Code: isolation.CodeApprovalUnavailable,
			Data: map[string]any{"path": path, "reason": "approval did not install authority"},
		}
	}
}
