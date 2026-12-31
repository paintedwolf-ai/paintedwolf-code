package toolexecution

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// applyPreInvokeBoundary prepares and reviews confinement.
func (e *Executor) applyPreInvokeBoundary(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
) (map[string]any, tools.ToolContext, bool, error) {
	var err error
	// Stamp SOCKS injection before building confinement requests.
	if socks, reject := capabilityrequest.ParseSocksProxyArg(args); reject != nil {
		return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	} else if socks {
		tc.Local.SocksProxyEnv = true
	}
	tc.Host.ExecutableAlternates = e.Network.execAlternates
	var hostResourceResolution *hostresources.ActionResolution
	args, hostResourceResolution, err = e.Network.expandHostResourceConnections(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	applyHostResourceResolution(&tc, hostResourceResolution)
	// Refuse retired unquoted @scratch operands before package preflight,
	// worker branch claims, native-operation dispatch, approval, or any effect.
	if err := e.Boundary.rejectRetiredScratchOperands(ctx, tool, profileID, args); err != nil {
		return nil, tc, false, err
	}
	// Refuse programs that expand a folder variable retired in this engine run
	// before package preflight, worker branch claims, approval, or any effect.
	if err := e.Boundary.rejectRetiredFolderVariables(ctx, tool, profileID, args, tc); err != nil {
		return nil, tc, false, err
	}
	// Pre-run readers inspect proven folder-variable values as data while the
	// executable command source stays intact for the evaluator.
	inspectArgs := e.Boundary.inspectionArgsForFolderVariables(ctx, tool, args, tc)
	if err := e.Boundary.preflightPackageExecution(ctx, tool, profileID, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	if err := e.Boundary.rejectPackageBoundaryWidening(ctx, tool, profileID, inspectArgs, tc); err != nil {
		return nil, tc, false, err
	}
	// A call that runs on the worker's private branch claims it before anything
	// reads the tree, so expansion and every review see where it runs.
	tc, err = e.prepareWorkerBranch(ctx, tool, profileID, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	// Scratch addresses and globs expand once, before secret resolution and
	// every card, so each card and the executed argv carry the same arguments.
	if tc.Invocation.NativeOperation == nil {
		args, err = e.Boundary.expandCommandOperands(ctx, tool, profileID, args, &tc)
		if err != nil {
			return nil, tc, false, err
		}
	}
	if tc.Invocation.NativeOperation != nil && tc.Invocation.NativeReview == nil {
		return nil, tc, false, fmt.Errorf("native operation requires retained exact review lifetime")
	}
	if tc.Invocation.NativeReview != nil {
		args, tc.Invocation.NativeInputs, err = tc.Invocation.NativeReview.Freeze(ctx, tool, args)
		if err != nil {
			return nil, tc, false, err
		}
	}
	// Recompute inspection args after branch/operand preparation so readers see
	// worker branch paths and expanded session operands, without mutating args.
	inspectArgs = e.Boundary.inspectionArgsForFolderVariables(ctx, tool, args, tc)
	// Capture one immutable version for both review and execution; cards retain references.
	secrets, resolveErr := e.Secrets.resolveSecretReferences(ctx, tool, inspectArgs, tc)
	if resolveErr != nil {
		return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, secretReferenceReject(resolveErr))
	}
	tc.Effects.Secrets = secrets
	ctx = secretcap.WithResolution(ctx, secrets)
	if tc.Invocation.Contract.SecretReferenceSurface.IsFile() && tool != toolcontract.ToolJqEdit && secrets != nil && secrets.HasUnsafeFileBytes() {
		return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{
			Code: policycode.SecretReferenceValueUnsafe,
			Data: map[string]any{"tool": tool},
		})
	}
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return nil, tc, false, reject
	}
	if request != nil {
		tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = request.ProcessControl, request.CredentialStore, request.HostExecution
	}
	ctx = egressgate.WithReviewedRecipients(ctx)
	ctx, err = reviewPreInvokeApprovals(e, ctx, tool, profileID, args, inspectArgs, tc, request, true)
	if err != nil {
		return nil, tc, false, err
	}
	if err := e.Boundary.preflightFileAccess(ctx, tool, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	if e.Boundary.sessionReadOverlay != nil {
		tc.Files.SessionReadPaths = append([]string(nil), e.Boundary.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	socketPreflight, err := e.Capabilities.preflightSocketCapability(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	applySocketPreflight(e.Capabilities, &tc, socketPreflight)
	tc.Local.AuthzRecorder = e.Approvals.authzRecorder
	directPreflight, err := e.Capabilities.preflightDirectIPCapability(
		ctx,
		tool,
		args,
		tc,
		socketPreflight != nil && socketPreflight.ApprovalSatisfied,
	)
	if err != nil {
		return nil, tc, false, err
	}
	applyDirectIPPreflight(e.Capabilities, &tc, directPreflight, args)
	// Live leases first, then combined or single-axis preflight.
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	listenPreflight, connectPreflight, err := e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	applyLocalNetworkPreflight(&tc, listenPreflight, connectPreflight)
	if err := e.Process.preflightExecutionCapability(ctx, tool, inspectArgs, &tc); err != nil {
		return nil, tc, false, err
	}
	if permission, ok := ctx.Value(capabilityReviewSecretKey{}).(*hitl.SecretPermission); ok {
		approveSecretPermission(tc.Effects.Secrets, permission)
	}
	// Policy, native path resolution, and execution share one request.
	if e.Boundary.pathGrantsSource != nil {
		tc.Files.PathGrantsSource = e.Boundary.pathGrantsSource
		tc.Files.PathGrants = e.Boundary.pathGrants(tc)
	}
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	tc.Files.GrantedWriteRoots = append([]string(nil), confReq.GrantedWriteRoots...)
	tc.Files.StandingWriteRoots = e.Boundary.standingWriteRoots(ctx, tc)
	if socketPreflight != nil && socketPreflight.ReviewedApproval != nil {
		tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, socketPreflight.ReviewedApproval.FileAccess...)
		tc.RecordCurrentActionReview(args, confReq, socketPreflight.ReviewedAction, socketPreflight.ReviewedApproval)
	}
	if directPreflight != nil && directPreflight.ReviewedApproval != nil {
		tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, directPreflight.ReviewedApproval.FileAccess...)
		tc.RecordCurrentActionReview(args, confReq, directPreflight.ReviewedAction, directPreflight.ReviewedApproval)
	}
	boundaryApproved := (socketPreflight != nil && socketPreflight.ApprovalSatisfied) ||
		(directPreflight != nil && directPreflight.ApprovalSatisfied) ||
		tc.Direct.DirectIPAuthorized ||
		len(tc.Socket.AuthorizedSocketDigests) > 0 ||
		tc.HasExecutionApproval()
	// Socket/direct outer actions reach profile policy.Evaluate with BoundaryApprovalSatisfied via applyPreInvokePolicy.
	if _, err := e.applyPreInvokePolicy(ctx, tool, profileID, inspectArgs, &tc, confReq, boundaryApproved); err != nil {
		return nil, tc, boundaryApproved, err
	}
	return args, tc, boundaryApproved, nil
}

// ReviewProgramCallCapabilities reviews a command program call's declared
// capability_request once before the program starts, populating tc with the
// approved grants so individual pipeline steps never re-ask for them.
func (e *Executor) ReviewProgramCallCapabilities(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc tools.ToolContext,
) (context.Context, map[string]any, tools.ToolContext, error) {
	if e == nil {
		return ctx, args, tc, nil
	}
	if strings.TrimSpace(tc.Invocation.Contract.Owner) == "" {
		if def, ok := e.definitionFor(tool); ok {
			tc.Invocation.Contract = def.Contract
		} else if contract, ok := toolcontract.Lookup(tool); ok {
			tc.Invocation.Contract = contract
		}
	}
	ctx = egressgate.WithReviewedRecipients(ctx)
	if socks, reject := capabilityrequest.ParseSocksProxyArg(args); reject != nil {
		return ctx, nil, tc, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	} else if socks {
		tc.Local.SocksProxyEnv = true
	}
	tc.Host.ExecutableAlternates = e.Network.execAlternates
	var hostResourceResolution *hostresources.ActionResolution
	var err error
	args, hostResourceResolution, err = e.Network.expandHostResourceConnections(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	applyHostResourceResolution(&tc, hostResourceResolution)
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return ctx, nil, tc, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
	inspectArgs := e.Boundary.inspectionArgsForFolderVariables(ctx, tool, args, tc)
	if request != nil {
		tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = request.ProcessControl, request.CredentialStore, request.HostExecution
	}
	ctx, err = reviewPreInvokeApprovals(e, ctx, tool, profileID, args, inspectArgs, tc, request, true)
	if err != nil {
		return ctx, nil, tc, err
	}
	if request == nil {
		return ctx, args, tc, nil
	}
	if err := e.Boundary.preflightFileAccess(ctx, tool, inspectArgs, &tc); err != nil {
		return ctx, nil, tc, err
	}
	if e.Boundary.sessionReadOverlay != nil {
		tc.Files.SessionReadPaths = append([]string(nil), e.Boundary.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	socketPreflight, err := e.Capabilities.preflightSocketCapability(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	applySocketPreflight(e.Capabilities, &tc, socketPreflight)
	tc.Local.AuthzRecorder = e.Approvals.authzRecorder
	directPreflight, err := e.Capabilities.preflightDirectIPCapability(
		ctx,
		tool,
		args,
		tc,
		socketPreflight != nil && socketPreflight.ApprovalSatisfied,
	)
	if err != nil {
		return ctx, nil, tc, err
	}
	applyDirectIPPreflight(e.Capabilities, &tc, directPreflight, args)
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	listenPreflight, connectPreflight, err := e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	applyLocalNetworkPreflight(&tc, listenPreflight, connectPreflight)
	if err := e.Process.preflightExecutionCapability(ctx, tool, inspectArgs, &tc); err != nil {
		return ctx, nil, tc, err
	}
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	tc.Files.GrantedWriteRoots = append([]string(nil), confReq.GrantedWriteRoots...)
	tc.Files.StandingWriteRoots = e.Boundary.standingWriteRoots(ctx, tc)
	return ctx, args, tc, nil
}

func applyHostResourceResolution(tc *tools.ToolContext, resolution *hostresources.ActionResolution) {
	if resolution == nil {
		return
	}
	tc.Host.HostResources = sortedHostResourceIDs(resolution.States)
	tc.Host.HostResourceFamilies = append([]string(nil), resolution.Families...)
	tc.Host.HostResourceAsk = append([]string(nil), resolution.Ask...)
	tc.Host.HostResourcePathExtra = append([]string(nil), resolution.PathExtra...)
	tc.Host.HostResourceEnv = append([]string(nil), resolution.ClientEnv...)
	tc.Host.RealizationWriteRoots = append([]string(nil), resolution.WriteRoots...)
	tc.Host.RealizationSockets = realizationSocketTargets(resolution)
}

// applyPreInvokePolicy evaluates policy constraints, file access checkpoints, and human approval.
func (e *Executor) applyPreInvokePolicy(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc *tools.ToolContext,
	confReq confine.Request,
	boundaryApprovalSatisfied bool,
) (map[string]any, error) {
	if e.Metadata.policy == nil {
		return args, nil
	}
	ctx = withReviewedNativeControlPlaneReads(ctx, *tc)
	// The call's one card carried every tool-policy reason decided before the
	// run. A reached stage may run under a different identity than the one
	// decided, so its review records all of them; coverage still requires each
	// reason the stage cites, and each file it changes, to have been on that card.
	if approved, ok := ctx.Value(preInvokeToolPolicyApprovedKey{}).([]preInvokeToolPolicyApproved); ok {
		var final *hitl.CheckpointResponse
		fileAccess := slices.Clone(tc.Files.ApprovedFileAccess)
		for _, preApproved := range approved {
			if !hitl.CheckpointAuthorizes(preApproved.final) || preApproved.approval == nil {
				continue
			}
			fileAccess = append(fileAccess, preApproved.accessFor(tool, *tc)...)
			tc.Files.ApprovedFileAccess = fileAccess
			confReq = e.Boundary.approvedConfineRequest(ctx, *tc, confReq)
			priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
			tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(priorEval), preApproved.shownTo(tool, *tc))
			final = preApproved.final
		}
		tc.Execution.AcceptOwnRevisions(ctx)
		if final != nil {
			priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
			recordAuthorizedCheckpoint(ctx, proposedActionFromPolicy(priorEval), final)
		}
	}
	if output := tc.Files.OutputApproval; output != nil && output.ExecutionID == tc.Invocation.ID {
		confReq = e.Boundary.approvedConfineRequest(ctx, *tc, confReq)
		priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
		tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(priorEval), output.Shown)
	}
	policyEval, decision, err := e.decideInvocation(ctx, tool, profileID, args, tc, confReq, boundaryApprovalSatisfied, nil)
	if err != nil {
		return nil, err
	}
	changesFiles := tc.Invocation.Contract.Supports(toolcontract.CapabilityFileChange) || tc.Invocation.Contract.LandsWorkerFiles
	needsGate := len(tc.Files.PolicyWriteGrants) != 0 || changesFiles && decision.RequiresApproval
	needsCheckpoint := needsGate || decision.RequiresApproval && !toolcontract.IsClass(tool, toolcontract.ClassProcessControl)
	if needsGate && e.Approvals.approvalGate == nil || needsCheckpoint && e.Approvals.checkpointMgr == nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable, BeforeEffect: true})
	}
	// A file change is asked when it is prepared, with its content. What the
	// action reads is opened before that, so such an action asks first.
	asksToRead := decision.RequiresApproval && decision.Approval != nil && decision.Approval.Decision.ReadsFile()
	if changesFiles && !asksToRead {
		if decision.Approval != nil {
			tc.Files.PreparedFileAccess = append([]pathgrant.Path(nil), decision.Approval.FileAccess...)
		} else if !boundaryApprovalSatisfied {
			tc.Files.PreparedFileAccess = nil
		}
		return args, nil
	}
	// A host process listing is reviewed inside its owner.
	if toolcontract.IsClass(tool, toolcontract.ClassProcessControl) {
		return args, nil
	}
	if decision.RequiresApproval {
		if refusal := unanswerableWrite(tool, args, *tc); refusal != nil {
			return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolrejection.AsToolReject(refusal))
		}
		recordAuthorityRequirement(ctx, tool, hitl.GrantKey(proposedActionFromPolicy(policyEval)).String(), "")
		if slot, ok := ctx.Value(preInvokeToolPolicyCaptureKey{}).(**hitl.ApprovalResult); ok && slot != nil {
			*slot = decision.Approval
		}
	}
	for decision.RequiresApproval {
		if e.Approvals.checkpointMgr == nil {
			return nil, fmt.Errorf("tool approval checkpoints not configured")
		}
		answered := func() {}
		if decision.Approval != nil && len(hitl.ProgramReads(proposedActionFromPolicy(policyEval), decision.Approval.Decision)) > 0 {
			if answered, err = tc.Files.ProgramReads.Ask(ctx); err != nil {
				return nil, err
			}
			if tc.Files.AdoptProgramReads("", tc.ReadUse()) {
				answered()
				confReq = e.Boundary.approvedConfineRequest(ctx, *tc, confReq)
				if policyEval, decision, err = e.decideInvocation(ctx, tool, profileID, args, tc, confReq, boundaryApprovalSatisfied, nil); err != nil {
					return nil, err
				}
				continue
			}
		}
		reviewedApproval := decision.Approval
		runArgs, err := e.Approvals.awaitApproval(ctx, tool, args, tc, reviewedApproval, confReq)
		answered()
		if err != nil {
			return nil, err
		}
		args = runArgs
		if reviewedApproval == nil {
			break
		}
		tc.Files.ApprovedFileAccess = append(slices.Clone(tc.Files.ApprovedFileAccess), reviewedApproval.FileAccess...)
		if e.Boundary.pathGrantsSource != nil {
			tc.Files.PathGrants = e.Boundary.pathGrants(*tc)
		}
		confReq = e.Boundary.approvedConfineRequest(ctx, *tc, confReq)
		if policyEval, decision, err = e.decideInvocation(ctx, tool, profileID, args, tc, confReq, boundaryApprovalSatisfied, reviewedApproval); err != nil {
			return nil, err
		}
	}
	return args, nil
}

// unanswerableWrite is the refusal that waits for one of the call's writes
// whatever a person answers, so no card offers that write. Git's own operations
// may change repository metadata.
func unanswerableWrite(tool string, args map[string]any, tc tools.ToolContext) error {
	native := tc.Invocation.NativeOperation
	if native == nil || native.Definition().ReadOnlyFacts().Contract.Owner == toolcontract.OwnerGit {
		return nil
	}
	for _, target := range nativePathTargetsFromArgs(tool, args, native) {
		if !target.Write {
			continue
		}
		if refusal := projectpaths.WriteRefusal(tc, target.Path); refusal != nil {
			return refusal
		}
	}
	return nil
}

// decideInvocation puts the invocation, as it stands, before the policy. An
// answer just given is recorded first, so the decision knows what it covered.
func (e *Executor) decideInvocation(
	ctx context.Context,
	tool, profileID string,
	args map[string]any,
	tc *tools.ToolContext,
	confReq confine.Request,
	boundaryApprovalSatisfied bool,
	answered *hitl.ApprovalResult,
) (platform.PolicyContext, *platform.PolicyDecision, error) {
	policyEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
	if answered != nil {
		tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(policyEval), answered)
	}
	policyEval.CurrentActionReview = tc.CurrentActionReview(args, confReq)
	policyEval.BoundaryApprovalSatisfied = boundaryApprovalSatisfied
	policyEval.PolicyWritesReviewed = boundaryApprovalSatisfied &&
		tc.HasExecutionApproval() &&
		(confReq.HostExecution || confReq.ProcessControl || confReq.CredentialStore)
	decision, err := e.Metadata.policy.Evaluate(ctx, policyEval)
	if err != nil {
		return policyEval, nil, err
	}
	return policyEval, decision, e.Approvals.checkPolicyDecision(ctx, policyEval, decision)
}

// approvedConfineRequest is the boundary the action runs under once an approval
// opened its files, so the approval's receipt still matches at the launch and at
// the write. An execution permit already fixed its own boundary.
func (e *Boundary) approvedConfineRequest(ctx context.Context, tc tools.ToolContext, reviewed confine.Request) confine.Request {
	if tc.HasExecutionApproval() {
		return reviewed
	}
	return e.actionConfineRequest(ctx, tc)
}

func (b *Boundary) preflightFileAccess(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	if err := b.preflightWriteRoot(ctx, tool, args, tc); err != nil {
		return err
	}
	if err := b.preflightReadPath(ctx, tool, args, tc); err != nil {
		return err
	}
	return b.preflightNativeControlPlaneReads(ctx, tool, args, tc)
}

// applySocketPreflight carries the socket preflight's authority into the call.
func applySocketPreflight(caps *Capabilities, tc *tools.ToolContext, preflight *socketCapabilityPreflightResult) {
	if preflight == nil {
		return
	}
	tc.Socket.SocketGrants = append([]confine.SocketGrant(nil), preflight.SocketGrants...)
	tc.Socket.DurableSocketGrants = append([]confine.SocketGrant(nil), preflight.DurableSocketGrants...)
	tc.Socket.AuthorizedSocketDigests = append([]string(nil), preflight.AuthorizedSocketDigests...)
	tc.Socket.SocketActionDigest = preflight.ActionDigest
	tc.Socket.SocketCapabilityRuntime = caps.socketRuntime
	tc.Socket.SocketAuthorizationSource = preflight.AuthorizationSource
	tc.Socket.SocketScopes = maps.Clone(preflight.SocketScopes)
}

// applyDirectIPPreflight carries the direct-network preflight into the call.
func applyDirectIPPreflight(caps *Capabilities, tc *tools.ToolContext, preflight *directIPCapabilityPreflightResult, args map[string]any) {
	if preflight == nil {
		return
	}
	tc.Direct.DirectIPRequested = preflight.Requested
	tc.Direct.DirectIPDeclared = append([]string(nil), preflight.Declared...)
	tc.Direct.DirectIPActionDigest = preflight.ActionDigest
	tc.Direct.DirectIPRequestDigest = preflight.RequestDigest
	tc.Direct.DirectIPConfineDigest = preflight.ConfineDigest
	tc.Direct.DirectIPAuthorized = preflight.Authorized
	tc.Direct.DirectIPCapabilityRuntime = caps.directIPRuntime
	tc.Direct.DirectIPLifecycle = caps.directIPLifecycle
	tc.Direct.DirectIPBackground = capabilityrequest.BoolArg(args, "background")
}

// applyLocalNetworkPreflight carries authorized local ports into the call.
func applyLocalNetworkPreflight(tc *tools.ToolContext, listen *tools.LocalListenResult, connect *tools.LoopbackConnectResult) {
	if listen != nil && listen.Authorized {
		tc.Local.LocalListenGranted = true
		tc.Local.LocalListenPorts = append([]uint16(nil), listen.Ports...)
	}
	if connect == nil || !connect.Authorized {
		return
	}
	if connect.RequiresOwnedListener {
		tc.Local.OwnedLoopbackPorts = append([]uint16(nil), connect.Ports...)
		return
	}
	tc.Local.LoopbackConnectGranted = true
	tc.Local.LoopbackConnectPorts = append([]uint16(nil), connect.Ports...)
}
