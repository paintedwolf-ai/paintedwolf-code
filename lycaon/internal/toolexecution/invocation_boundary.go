package toolexecution

import (
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/toolprofiles"

	"github.com/lycaon/lycaon/internal/capabilityrequest"

	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
	if tc.Invocation.Contract.SecretReferenceSurface.IsFile() && tool != "jq_edit" && secrets != nil && secrets.HasUnsafeFileBytes() {
		return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, &toolrejection.ToolReject{
			Code: "SECRET_REFERENCE_VALUE_UNSAFE",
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
	if socketPreflight != nil {
		tc.Socket.SocketGrants = append([]confine.SocketGrant(nil), socketPreflight.SocketGrants...)
		tc.Socket.DurableSocketGrants = append([]confine.SocketGrant(nil), socketPreflight.DurableSocketGrants...)
		tc.Socket.AuthorizedSocketDigests = append([]string(nil), socketPreflight.AuthorizedSocketDigests...)
		tc.Socket.SocketActionDigest = socketPreflight.ActionDigest
		tc.Socket.SocketCapabilityRuntime = e.Capabilities.socketRuntime
		tc.Socket.SocketAuthorizationSource = socketPreflight.AuthorizationSource
		tc.Socket.SocketScopes = append([]string(nil), socketPreflight.SocketScopes...)
		tc.Socket.SocketGrantStates = append([]string(nil), socketPreflight.SocketGrantStates...)
	}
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
	if directPreflight != nil {
		tc.Direct.DirectIPRequested = directPreflight.Requested
		tc.Direct.DirectIPDeclared = append([]string(nil), directPreflight.Declared...)
		tc.Direct.DirectIPActionDigest = directPreflight.ActionDigest
		tc.Direct.DirectIPRequestDigest = directPreflight.RequestDigest
		tc.Direct.DirectIPConfineDigest = directPreflight.ConfineDigest
		tc.Direct.DirectIPAuthorized = directPreflight.Authorized
		tc.Direct.DirectIPCapabilityRuntime = e.Capabilities.directIPRuntime
		tc.Direct.DirectIPLifecycle = e.Capabilities.directIPLifecycle
		tc.Direct.DirectIPBackground = capabilityrequest.BoolArg(args, "background")
	}
	// Live leases first, then combined or single-axis preflight.
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	listenPreflight, connectPreflight, err := e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err != nil {
		return nil, tc, false, err
	}
	if listenPreflight != nil && listenPreflight.Authorized {
		tc.Local.LocalListenGranted = true
		tc.Local.LocalListenPorts = append([]uint16(nil), listenPreflight.Ports...)
	}
	if connectPreflight != nil && connectPreflight.Authorized && connectPreflight.RequiresOwnedListener {
		tc.Local.OwnedLoopbackPorts = append([]uint16(nil), connectPreflight.Ports...)
	}
	if connectPreflight != nil && connectPreflight.Authorized && !connectPreflight.RequiresOwnedListener {
		tc.Local.LoopbackConnectGranted = true
		tc.Local.LoopbackConnectPorts = append([]uint16(nil), connectPreflight.Ports...)
	}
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
	if socketPreflight != nil {
		tc.Socket.SocketGrants = append([]confine.SocketGrant(nil), socketPreflight.SocketGrants...)
		tc.Socket.DurableSocketGrants = append([]confine.SocketGrant(nil), socketPreflight.DurableSocketGrants...)
		tc.Socket.AuthorizedSocketDigests = append([]string(nil), socketPreflight.AuthorizedSocketDigests...)
		tc.Socket.SocketActionDigest = socketPreflight.ActionDigest
		tc.Socket.SocketCapabilityRuntime = e.Capabilities.socketRuntime
		tc.Socket.SocketAuthorizationSource = socketPreflight.AuthorizationSource
		tc.Socket.SocketScopes = append([]string(nil), socketPreflight.SocketScopes...)
		tc.Socket.SocketGrantStates = append([]string(nil), socketPreflight.SocketGrantStates...)
	}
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
	if directPreflight != nil {
		tc.Direct.DirectIPRequested = directPreflight.Requested
		tc.Direct.DirectIPDeclared = append([]string(nil), directPreflight.Declared...)
		tc.Direct.DirectIPActionDigest = directPreflight.ActionDigest
		tc.Direct.DirectIPRequestDigest = directPreflight.RequestDigest
		tc.Direct.DirectIPConfineDigest = directPreflight.ConfineDigest
		tc.Direct.DirectIPAuthorized = directPreflight.Authorized
		tc.Direct.DirectIPCapabilityRuntime = e.Capabilities.directIPRuntime
		tc.Direct.DirectIPLifecycle = e.Capabilities.directIPLifecycle
		tc.Direct.DirectIPBackground = capabilityrequest.BoolArg(args, "background")
	}
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	listenPreflight, connectPreflight, err := e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err != nil {
		return ctx, nil, tc, err
	}
	if listenPreflight != nil && listenPreflight.Authorized {
		tc.Local.LocalListenGranted = true
		tc.Local.LocalListenPorts = append([]uint16(nil), listenPreflight.Ports...)
	}
	if connectPreflight != nil && connectPreflight.Authorized && connectPreflight.RequiresOwnedListener {
		tc.Local.OwnedLoopbackPorts = append([]uint16(nil), connectPreflight.Ports...)
	}
	if connectPreflight != nil && connectPreflight.Authorized && !connectPreflight.RequiresOwnedListener {
		tc.Local.LoopbackConnectGranted = true
		tc.Local.LoopbackConnectPorts = append([]uint16(nil), connectPreflight.Ports...)
	}
	if err := e.Process.preflightExecutionCapability(ctx, tool, inspectArgs, &tc); err != nil {
		return ctx, nil, tc, err
	}
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	tc.Files.GrantedWriteRoots = append([]string(nil), confReq.GrantedWriteRoots...)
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
	// reason the stage cites to have been on that card.
	if approvedByTool, ok := ctx.Value(preInvokeToolPolicyApprovedKey{}).(map[string]preInvokeToolPolicyApproved); ok {
		var final *hitl.CheckpointResponse
		fileAccess := slices.Clone(tc.Files.ApprovedFileAccess)
		for _, key := range slices.Sorted(maps.Keys(approvedByTool)) {
			preApproved := approvedByTool[key]
			if !hitl.CheckpointAuthorizes(preApproved.final) || preApproved.approval == nil {
				continue
			}
			fileAccess = append(fileAccess, preApproved.approval.FileAccess...)
			tc.Files.ApprovedFileAccess = fileAccess
			priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
			tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(priorEval), preApproved.approval)
			final = preApproved.final
		}
		if final != nil {
			priorEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
			recordAuthorizedCheckpoint(ctx, proposedActionFromPolicy(priorEval), final)
		}
	}
	policyEval := e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
	policyEval.CurrentActionReview = tc.CurrentActionReview(args, confReq)
	policyEval.BoundaryApprovalSatisfied = boundaryApprovalSatisfied
	policyEval.PolicyWritesReviewed = boundaryApprovalSatisfied &&
		tc.HasExecutionApproval() &&
		(confReq.HostExecution || confReq.ProcessControl || confReq.CredentialStore)
	decision, err := e.Metadata.policy.Evaluate(ctx, policyEval)
	if err != nil {
		return nil, err
	}
	if decision.Blocked {
		e.Approvals.recordToolDenied(ctx, policyEval, decision, decision.Approval)
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolprofiles.PolicyBlockReject(decision, tool, profileID))
	}
	if len(tc.Files.PolicyWriteGrants) != 0 && (e.Approvals.approvalGate == nil || e.Approvals.checkpointMgr == nil) {
		return nil, fmt.Errorf("agent policy write requires the approval gate")
	}
	if tc.Invocation.Contract.Supports(toolcontract.CapabilityFileChange) {
		if decision.RequiresApproval && (e.Approvals.approvalGate == nil || e.Approvals.checkpointMgr == nil) {
			return nil, fmt.Errorf("file change approval checkpoints not configured")
		}
		if decision.Approval != nil {
			tc.Files.PreparedFileAccess = append([]pathgrant.Path(nil), decision.Approval.FileAccess...)
		} else if !boundaryApprovalSatisfied {
			tc.Files.PreparedFileAccess = nil
		}
		return args, nil
	}
	// Process operations review their resolved instances inside the owner.
	if tool == "process_list" || tool == "process_signal" {
		return args, nil
	}
	if decision.RequiresApproval {
		recordAuthorityRequirement(ctx, tool, hitl.GrantKey(proposedActionFromPolicy(policyEval)), "")
		if slot, ok := ctx.Value(preInvokeToolPolicyCaptureKey{}).(**hitl.ApprovalResult); ok && slot != nil {
			*slot = decision.Approval
		}
	}
	for decision.RequiresApproval {
		if e.Approvals.checkpointMgr == nil {
			return nil, fmt.Errorf("tool approval checkpoints not configured")
		}
		reviewedApproval := decision.Approval
		runArgs, err := e.Approvals.awaitApproval(ctx, tool, args, *tc, reviewedApproval, confReq)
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
		policyEval = e.Boundary.preInvokePolicyContext(tool, profileID, args, *tc, confReq)
		tc.RecordCurrentActionReview(args, confReq, proposedActionFromPolicy(policyEval), reviewedApproval)
		policyEval.CurrentActionReview = tc.CurrentActionReview(args, confReq)
		policyEval.BoundaryApprovalSatisfied = boundaryApprovalSatisfied
		policyEval.PolicyWritesReviewed = boundaryApprovalSatisfied &&
			tc.HasExecutionApproval() &&
			(confReq.HostExecution || confReq.ProcessControl || confReq.CredentialStore)
		decision, err = e.Metadata.policy.Evaluate(ctx, policyEval)
		if err != nil {
			return nil, err
		}
		if decision.Blocked {
			e.Approvals.recordToolDenied(ctx, policyEval, decision, decision.Approval)
			return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolprofiles.PolicyBlockReject(decision, tool, profileID))
		}
	}
	return args, nil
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
