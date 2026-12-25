package toolexecution

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/hostresources"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	if reject := e.Boundary.continueTypedLine(inspectArgs, &tc); reject != nil {
		return nil, tc, false, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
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
	if tc.Invocation.Typed != nil {
		// The input is sent as given; what is judged is the line it makes.
		inspectArgs = tc.Invocation.Typed.Args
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
	e.applySocketPreflight(&tc, socketPreflight)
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
	e.applyDirectIPPreflight(&tc, directPreflight, args)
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
	if typed := tc.Invocation.Typed; typed != nil && typed.Next.Line.Text != "" {
		typed.Next.Review = tc.CurrentActionReview(inspectArgs, confReq)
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
	e.applySocketPreflight(&tc, socketPreflight)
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
	e.applyDirectIPPreflight(&tc, directPreflight, args)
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
	if typed := tc.Invocation.Typed; typed != nil && typed.Review != nil {
		tc.ContinueReview(args, confReq, proposedActionFromPolicy(policyEval), typed.Review)
	}
	policyEval.CurrentActionReview = tc.CurrentActionReview(args, confReq)
	policyEval.BoundaryApprovalSatisfied = boundaryApprovalSatisfied
	policyEval.PolicyWritesReviewed = boundaryApprovalSatisfied &&
		tc.HasExecutionApproval() &&
		(confReq.HostExecution || confReq.ProcessControl || confReq.CredentialStore)
	decision, err := e.Metadata.policy.Evaluate(ctx, policyEval)
	if err != nil {
		return nil, err
	}
	if err := e.Approvals.checkPolicyDecision(ctx, policyEval, decision); err != nil {
		return nil, err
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
	if toolcontract.IsClass(tool, toolcontract.ClassProcessControl) {
		return args, nil
	}
	if decision.RequiresApproval {
		recordAuthorityRequirement(ctx, tool, hitl.GrantKey(proposedActionFromPolicy(policyEval)).String(), "")
		if slot, ok := ctx.Value(preInvokeToolPolicyCaptureKey{}).(**hitl.ApprovalResult); ok && slot != nil {
			*slot = decision.Approval
		}
	}
	for decision.RequiresApproval {
		if e.Approvals.checkpointMgr == nil {
			return nil, fmt.Errorf("tool approval checkpoints not configured")
		}
		reviewedApproval := decision.Approval
		runArgs, err := e.Approvals.awaitApproval(ctx, tool, args, tc, reviewedApproval, confReq)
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
		if err := e.Approvals.checkPolicyDecision(ctx, policyEval, decision); err != nil {
			return nil, err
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

// applySocketPreflight carries the socket preflight's authority into the call.
func (e *Executor) applySocketPreflight(tc *tools.ToolContext, preflight *socketCapabilityPreflightResult) {
	if preflight == nil {
		return
	}
	tc.Socket.SocketGrants = append([]confine.SocketGrant(nil), preflight.SocketGrants...)
	tc.Socket.DurableSocketGrants = append([]confine.SocketGrant(nil), preflight.DurableSocketGrants...)
	tc.Socket.AuthorizedSocketDigests = append([]string(nil), preflight.AuthorizedSocketDigests...)
	tc.Socket.SocketActionDigest = preflight.ActionDigest
	tc.Socket.SocketCapabilityRuntime = e.Capabilities.socketRuntime
	tc.Socket.SocketAuthorizationSource = preflight.AuthorizationSource
	tc.Socket.SocketScopes = maps.Clone(preflight.SocketScopes)
}

// applyDirectIPPreflight carries the direct-network preflight into the call.
func (e *Executor) applyDirectIPPreflight(tc *tools.ToolContext, preflight *directIPCapabilityPreflightResult, args map[string]any) {
	if preflight == nil {
		return
	}
	tc.Direct.DirectIPRequested = preflight.Requested
	tc.Direct.DirectIPDeclared = append([]string(nil), preflight.Declared...)
	tc.Direct.DirectIPActionDigest = preflight.ActionDigest
	tc.Direct.DirectIPRequestDigest = preflight.RequestDigest
	tc.Direct.DirectIPConfineDigest = preflight.ConfineDigest
	tc.Direct.DirectIPAuthorized = preflight.Authorized
	tc.Direct.DirectIPCapabilityRuntime = e.Capabilities.directIPRuntime
	tc.Direct.DirectIPLifecycle = e.Capabilities.directIPLifecycle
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

// TypingTerminals answers what the host knows of a session's terminals.
type TypingTerminals interface {
	// Typing returns the unfinished line.
	Typing(sessionID, terminalID string) hitl.HeldTyping
	// MayReachShell reports whether a shell may read what is typed now.
	MayReachShell(sessionID, terminalID string) bool
}

// SetTypingTerminals supplies the terminals that earlier calls typed into.
func (e *Boundary) SetTypingTerminals(terminals TypingTerminals) {
	if e != nil {
		e.typingTerminals = terminals
	}
}

// continueTypedLine joins terminal input to the line it continues, so a command
// typed in parts is judged as the command that runs.
func (e *Boundary) continueTypedLine(args map[string]any, tc *tools.ToolContext) *toolrejection.ToolReject {
	arg := tc.Invocation.Contract.KeystrokeArg
	if arg == "" || e.typingTerminals == nil {
		return nil
	}
	id, _ := args["id"].(string)
	id = strings.TrimSpace(id)
	typed := e.typingTerminals.Typing(tc.Identity.SessionID, id).Continue(arg, args)
	if typed.RunsChanged && e.typingTerminals.MayReachShell(tc.Identity.SessionID, id) {
		return &toolrejection.ToolReject{Code: policycode.TerminalLineUnknown}
	}
	if typed.Next.Line.TooLong() {
		return &toolrejection.ToolReject{
			Code: policycode.TerminalCommandTooLong,
			Data: map[string]any{"max_bytes": commandsurface.MaxTypedCommandBytes},
		}
	}
	tc.Invocation.Typed = &typed
	return nil
}
