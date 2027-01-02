package toolexecution

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *Boundary) preflightReadPath(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	if !tc.Invocation.Contract.Supports(toolcontract.CapabilityReadPath) {
		return nil
	}
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if request == nil || len(request.ReadPaths) == 0 {
		return nil
	}
	// What is closed to the call's programs decides which path asks.
	e.readPathRules(ctx, tc)
	for _, path := range request.ReadPaths {
		if err := e.authorizeReadPath(ctx, tool, args, tc, path); err != nil {
			return err
		}
	}
	if tc.Files.PackageExecution != nil {
		tc.Files.PackageExecution.ApprovedReadPaths = request.ReadPaths
	}
	return nil
}

// ReviewRedirectRead asks for an input redirect or sourced script that belongs
// to no single command, then for protected-read access when the call may not
// open the file yet. A refusal returns tc unchanged.
func (e *Boundary) ReviewRedirectRead(ctx context.Context, tc tools.ToolContext, read tools.RedirectRead) (tools.ToolContext, error) {
	if !read.Closed && e.Approvals.approvalGate == nil {
		return tc, nil
	}
	path := read.Path
	args := map[string]any{"command": read.Operator + " " + path}
	access, err := e.reviewOutsideRead(ctx, tc, read)
	if err != nil {
		return tc, err
	}
	reviewed := tc
	reviewed.Files.ApprovedFileAccess = access
	if !read.Closed {
		return reviewed, nil
	}
	if err := e.authorizeReadPath(ctx, "command", args, &reviewed, path); err != nil {
		return tc, err
	}
	if e.sessionReadOverlay != nil {
		reviewed.Files.SessionReadPaths = append([]string(nil), e.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	// A single-use approval installs no session grant but covers this open.
	reviewed.Files.SessionReadPaths = append(slices.Clone(reviewed.Files.SessionReadPaths), path)
	reviewed.Files.ClosedPlaces = reviewed.Files.ClosedPlaces.Open(path, pathrule.Read)
	return reviewed, nil
}

// reviewOutsideRead evaluates the opening of one file through the action gate
// and returns the exact access this invocation has once it is allowed.
func (e *Boundary) reviewOutsideRead(ctx context.Context, tc tools.ToolContext, read tools.RedirectRead) ([]pathgrant.Path, error) {
	if e.Approvals.approvalGate == nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, toolcontract.ToolRead, tc.Identity.Agent, map[string]any{"path": read.Path}, &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable, Data: map[string]any{"reason": "file approval is not configured"},
		})
	}
	tc.Files.AdoptProgramReads(read.At, read.Use)
	for {
		action, result, err := e.decideRedirect(ctx, &tc, tc.EffectActionID(), read.Operator, hitl.NativePathTarget{Path: read.Path}, read.Use)
		if err != nil {
			return nil, err
		}
		if result == nil {
			return tc.Files.ApprovedFileAccess, nil
		}
		if !result.Required() {
			return append(slices.Clone(tc.Files.ApprovedFileAccess), result.FileAccess...), nil
		}
		answered, err := tc.Files.ProgramReads.Ask(ctx)
		if err != nil {
			return nil, err
		}
		if tc.Files.AdoptProgramReads(read.At, read.Use) {
			answered()
			continue
		}
		named := hitl.NamedReadsForStatement(action, result.Decision)
		final, err := e.Approvals.awaitActionApproval(ctx, action, action.Invocation.Args, tc, result)
		// Taking a lasting approval back must stop the next opening too.
		if err == nil && final.Result != nil && len(final.Result.GrantIDs) == 0 {
			switch {
			case read.At != "":
				tc.Files.ProgramReads.OpenAt(named, read.At)
			case read.ForProgram:
				tc.Files.ProgramReads.Open(hitl.ProgramReads(action, result.Decision))
			}
		}
		answered()
		if err != nil {
			return nil, err
		}
		approvedAccess := append(slices.Clone(tc.Files.ApprovedFileAccess), result.FileAccess...)
		if canonical := fspath.CanonicalPath(read.Path); canonical != "" {
			approvedAccess = append(approvedAccess, pathgrant.Path{Path: canonical, Access: pathgrant.AccessRead})
		}
		return approvedAccess, nil
	}
}

// decideRedirect puts the opening of a redirect's file, in either direction,
// before the action gate together with what the call's card already answered.
// A result that is not Required opens the file without another question.
func (e *Boundary) decideRedirect(ctx context.Context, tc *tools.ToolContext, executionID, operator string, target hitl.NativePathTarget, use toolcontract.ReadUse) (hitl.ProposedAction, *hitl.ApprovalResult, error) {
	tc.Execution = tools.InvocationExecution{}
	action := e.outsideFileAction(ctx, *tc, executionID, operator, target)
	if !target.Write {
		action.Invocation.OnlyReads = !use.MaySend
	}
	args := action.Invocation.Args
	confReq := e.actionConfineRequest(ctx, *tc)
	call, _ := ctx.Value(callApprovalsKey{}).(*callApprovals)
	for _, approval := range call.redirectApprovals(action.Invocation.OnlyReads) {
		tc.RecordCurrentActionReview(args, confReq, action, approval)
	}
	if review := tc.CurrentActionReview(args, confReq); review != nil {
		review.ActionID = executionID
		action.Invocation.CurrentActionReview = review
	}
	result, err := e.evaluateFileRead(ctx, *tc, action)
	if err != nil || result == nil {
		return action, nil, err
	}
	if hitl.CurrentActionReviewCovers(action, result) {
		covered := *result
		covered.Decision, result = nil, &covered
	}
	return action, result, nil
}

// evaluateFileRead puts the opening of files before the action gate.
func (e *Boundary) evaluateFileRead(ctx context.Context, tc tools.ToolContext, action hitl.ProposedAction) (*hitl.ApprovalResult, error) {
	result, err := e.Approvals.approvalGate.Evaluate(ctx, action)
	if err != nil || result == nil {
		return nil, err
	}
	if result.Denied {
		data := denyRejectData(platform.PolicyContext{ToolName: action.Invocation.Tool, ProfileID: tc.Identity.Agent}, result)
		data["path"] = action.Invocation.Files[0]
		return nil, &toolrejection.ToolReject{Code: result.DenyCode, Data: data, FailureClass: api.FailureClassPolicyRejection}
	}
	return result, nil
}

// outsideFileAction is the action of opening one file for a redirect or a
// sourced script. The host opens it and starts no program, so it is a native
// read or write of the file.
func (e *Boundary) outsideFileAction(ctx context.Context, tc tools.ToolContext, executionID, operator string, target hitl.NativePathTarget) hitl.ProposedAction {
	tool := toolcontract.ToolRead
	if target.Write {
		tool = toolcontract.ToolWrite
	}
	words := commandprogram.ArgvReview{OperationID: tool, Command: operator, Operands: []string{target.Path}, Options: []commandprogram.ReviewedOption{}}
	action := callAction(tool, words.Arguments(), tc, e.actionConfineRequest(ctx, tc))
	action.Invocation.ActionID = executionID
	action.Invocation.BoundStages = []toolcontract.ExecutionStage{{ExecutionID: executionID, OperationID: tool, Argv: []string{operator, target.Path}}}
	action.Presentation.Command = operator + " " + target.Path
	action.Invocation.Files = []string{target.Path}
	action.Invocation.ResolvedFiles = []string{fspath.CanonicalPath(target.Path)}
	action.Invocation.EntryFiles = []string{fspath.EntryPath(target.Path)}
	action.Invocation.NativePathTargets = []hitl.NativePathTarget{target}
	return action
}

func (e *Boundary) authorizeReadPath(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, path string) error {
	if e.readPathPreflight == nil {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxApprovalUnavailable,
			Data: map[string]any{"reason": "read-path approval is not configured"},
		})
	}
	res, err := e.readPathPreflight(ctx, tool, args, *tc, path)
	if err != nil {
		return e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, err)
	}
	if !res.Authorized {
		return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args,
			pathPreflightReject(tool, args, *tc, "read_path", path, policycode.SandboxReadPathDenied, res))
	}
	if res.ControlPlanePermit != nil {
		tc.Files.ControlPlanePermits = append(slices.Clone(tc.Files.ControlPlanePermits), res.ControlPlanePermit)
	}
	if len(res.FileAccess) > 0 {
		tc.Files.ApprovedFileAccess = append(slices.Clone(tc.Files.ApprovedFileAccess), res.FileAccess...)
	}
	return nil
}

func (e *Boundary) preflightNativeControlPlaneReads(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	if e.readPathPreflight == nil {
		return nil
	}
	named := map[string]bool{}
	for _, path := range exactNativeReadOperands(ctx, *tc) {
		if !projectpaths.IsExactHostSpillRead(*tc, path) {
			named[path] = true
		}
	}
	if len(named) == 0 {
		return nil
	}
	var targets []string
	for _, target := range nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation) {
		path := target.Path
		if target.Write || !named[path] ||
			!confine.ControlPlanePathDenied(path, false, tc.Host.SessionScratchDir, tc.Host.SessionOutputDir) {
			continue
		}
		delete(named, path)
		targets = append(targets, path)
	}
	if len(targets) == 0 {
		return nil
	}
	inputs := tools.ActionConfineInputsForContext(*tc, nil)
	scope := confine.ControlPlaneAccessScope{
		Roots: inputs.Roots, View: inputs.View, SessionScratch: inputs.SessionScratchRoot, SessionOutput: inputs.SessionOutputRoot,
	}
	// Decide before asking so a later unopenable operand does not waste a card.
	for _, path := range targets {
		if !confine.ExactReadAsksInScope(path, scope) {
			return e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
				Code: policycode.SandboxControlPlaneDenied,
				Data: map[string]any{"path": path, "capability": "read_path"},
			})
		}
	}
	for _, path := range targets {
		if err := e.authorizeReadPath(ctx, tool, args, tc, path); err != nil {
			return err
		}
	}
	return nil
}

func exactNativeReadOperands(ctx context.Context, tc tools.ToolContext) []string {
	if !tc.NativeControlPlaneReadIdentity().NativeRead || len(tc.Invocation.NativeStages) != 1 {
		return nil
	}
	argv := tc.Invocation.NativeStages[0].Argv
	if len(argv) < 2 {
		return nil
	}
	var paths []string
	for _, operand := range argv[1:] {
		if path := tc.ExactControlPlaneReadPath(ctx, operand); path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

// withPreparedNativeControlPlaneReads lets the rest of a pre-run review judge
// the exact native reads the card grants once as granted; the run reads them
// only through the permits that answer installs.
func withPreparedNativeControlPlaneReads(ctx context.Context, review *hitl.PreparedApproval) context.Context {
	if review == nil || review.Request.ApprovalPlan == nil {
		return ctx
	}
	var paths []string
	for _, option := range review.Request.ApprovalPlan.Options {
		for _, delta := range option.Authority {
			if delta.Grant == nil || delta.Grant.Predicate.ControlPlane == nil {
				continue
			}
			if access := delta.Grant.Predicate.ControlPlane; access.NativeRead && access.Binding.Access == confine.AccessRead {
				paths = append(paths, access.Binding.Path)
			}
		}
	}
	return settings.WithExactControlPlaneReads(ctx, paths)
}

func withReviewedNativeControlPlaneReads(ctx context.Context, tc tools.ToolContext) context.Context {
	identity := tc.NativeControlPlaneReadIdentity()
	var paths []string
	for _, permit := range tc.Files.ControlPlanePermits {
		if path := permit.NativeReadPath(identity); path != "" {
			paths = append(paths, path)
		}
	}
	// Project spills have their own exact native read door. The approval
	// gate still evaluates explicit deny rules against the original action.
	for _, path := range exactNativeReadOperands(ctx, tc) {
		if projectpaths.IsExactHostSpillRead(tc, path) {
			paths = append(paths, path)
		}
	}
	return settings.WithExactControlPlaneReads(ctx, paths)
}

func appendUniqueReadPaths(existing, requested []string) []string {
	out := existing
	for _, path := range requested {
		canon := fspath.CanonicalPath(path)
		if canon == "" {
			canon = path
		}
		dup := slices.ContainsFunc(out, func(prev string) bool {
			prevCanon := fspath.CanonicalPath(prev)
			if prevCanon == "" {
				prevCanon = prev
			}
			return confine.PathEqual(prevCanon, canon)
		})
		if !dup {
			out = append(out, path)
		}
	}
	return out
}
