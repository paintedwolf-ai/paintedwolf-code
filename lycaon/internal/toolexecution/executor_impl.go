package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/argv"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/hostctx"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/scratchexport"
	"github.com/lycaon/lycaon/internal/socketref"
	"github.com/lycaon/lycaon/internal/toolcommand"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsecrets"
	"github.com/lycaon/lycaon/pkg/api"
)

// networkEgressTool is the synthetic ProposedAction.Tool for an egress approval.
const networkEgressTool = "network"

// Invoke runs policy checks then delegates to the tool registry.
func (e *Executor) Invoke(ctx context.Context, qualifiedName string, args map[string]any, tc tools.ToolContext) (out string, err error) {
	ctx = withoutInheritedProgramBindings(ctx)
	ctx = withAuthorityExecutionWitness(ctx)
	ctx, socketScope := socketref.WithScope(ctx)
	defer socketScope.Close()
	args = capabilityrequest.CanonicalArguments(args)
	tc.BeginInvocation()
	defer func() { tc.Effects.Secrets.Finish(ctx) }()
	// Exits render their own rejects; this is the backstop for one that does not.
	defer func() {
		if err != nil && !errors.Is(err, context.Canceled) && toolrejection.AsToolReject(err) == nil {
			var socketErr *confine.SocketResolveError
			if errors.As(err, &socketErr) || errors.Is(err, socketref.ErrUnbound) && len(tc.Socket.SocketGrants) > 0 {
				if socketErr == nil {
					socketErr = &confine.SocketResolveError{Code: confine.SocketResolveChanged, Err: err}
				}
				err = e.Rejections.settleReject(ctx, qualifiedName, tc.Identity.Agent, args, capabilityrequest.SocketResolveReject(socketErr))
			}
		}
		err = e.Rejections.renderUnrenderedReject(qualifiedName, err)
		if tc.Effects.Out != nil && strings.HasPrefix(qualifiedName, "mcp_") {
			tc.Effects.Out.Facts.ProviderErrorCode = oar.MCPMachineErrorCode(err)
		}
	}()
	// Hold one MCP generation through approval and dispatch.
	releaseDefinition := e.Metadata.registry.LeasePrefix(qualifiedName, "mcp_")
	defer releaseDefinition()
	profileID := tc.Identity.Agent
	if profileID == "" {
		profileID = e.defaultProfile
	}
	tc.Identity.Agent = profileID
	contract := tc.Invocation.Contract
	if contract.Owner == "" {
		if definition, ok := e.definitionFor(qualifiedName); ok {
			contract = definition.Contract
		}
	}
	tc.Invocation.Contract = contract
	ctx = tools.WithRecoveryContract(ctx, qualifiedName, contract)
	ctx = invocationContext(ctx, tc)
	if tc.Source.AskMode {
		tc.Source.ReadOnly = true
		definition, ok := e.definitionFor(qualifiedName)
		if !ok || !tools.AllowedInAsk(definition.Meta) {
			reject := tools.AskModeReject(qualifiedName)
			stampAskModeRejectState(ctx, tc, reject)
			return "", e.Rejections.rejectBeforeInvoke(ctx, qualifiedName, profileID, args, reject)
		}
	}
	if retained, entry := e.programEntries[qualifiedName]; entry && (tc.Source.AskMode || retained == nil || !retained(args)) {
		return e.invokeProgramEntry(ctx, qualifiedName, profileID, args, tc)
	}
	if reject := e.validateInvocation(ctx, qualifiedName, profileID, args, &tc); reject != nil {
		if !toolreach.FromContext(ctx).Known() && turnReachKnown(tc) {
			ctx = toolreach.WithRequest(ctx, tools.TurnReach(tc))
		}
		return "", e.Rejections.rejectBeforeInvoke(ctx, qualifiedName, profileID, args, reject)
	}
	if reject, err := admitCredentialFiles(ctx, qualifiedName, tc); err != nil {
		return "", err
	} else if reject != nil {
		return "", e.Rejections.rejectBeforeInvoke(ctx, qualifiedName, profileID, args, reject)
	}
	secretUse, parseErr := parseSecretUse(qualifiedName, tc.Invocation.Contract, args)
	if parseErr != nil {
		return "", e.Rejections.rejectBeforeInvoke(ctx, qualifiedName, profileID, args, toolrejection.AsToolReject(parseErr))
	}
	ctx = withSecretUse(ctx, secretUse)
	ctx = egressgate.WithReviewedRecipients(ctx)
	args, tc, _, err = e.applyPreInvokeBoundary(ctx, qualifiedName, profileID, args, tc)
	if err != nil {
		return "", err
	}
	canonicalArgs := args
	ctx, executionArgs, err := e.prepareOwnerDispatch(ctx, qualifiedName, profileID, canonicalArgs, &tc, nil)
	if err != nil {
		return "", err
	}
	var terminalStop *toolrejection.ToolReject
	tc.Effects.ReportTerminalStop = func(stop *toolrejection.ToolReject) { terminalStop = stop }
	out, err = e.Metadata.registry.Run(ctx, qualifiedName, executionArgs, tc)
	if err == nil && terminalStop != nil {
		err = terminalStop
	}
	// A consumer may echo what it received; results carry references, never resolved values.
	out = tc.Effects.Secrets.ReferenceEchoes(out)
	err = toolsecrets.ReferenceEchoesInError(tc.Effects.Secrets, err)
	if errors.Is(err, context.Canceled) {
		return out, err
	}
	capabilityDenied := e.Rejections.takeCapabilityDenial(tc.Identity.SessionID, tc.Identity.ToolCallID, tc.EffectActionID())

	if err != nil {
		if capabilityDenied && toolrejection.AsToolReject(err) == nil {
			return out, fmt.Errorf("%w\n\n%s", err, e.Approvals.outcomeMessage(approvaloutcome.CodeApprovalDenied, nil))
		}
		if host := toolrejection.HostRefusal(err); host != nil {
			return out, host
		}
		displayCmd := commandsurface.PrimaryCommandLine(canonicalArgs, nil)
		if tr := toolrejection.AsToolReject(err); tr != nil {
			return out, e.Rejections.settleReject(ctx, qualifiedName, profileID, canonicalArgs, tr)
		}
		owner := tc.Invocation.Contract.Owner
		if tr := toolrejection.GitFailureObservation(err); tr != nil {
			return "", e.Rejections.settleReject(ctx, qualifiedName, profileID, canonicalArgs,
				toolrejection.CompleteFailureMetadata(tr, qualifiedName, owner))
		}
		if tr := toolcommand.ArgvShapeObservation(qualifiedName, err); tr != nil {
			return "", e.Rejections.settleReject(ctx, qualifiedName, profileID, canonicalArgs,
				toolrejection.CompleteFailureMetadata(tr, qualifiedName, owner))
		}
		if tr := toolrejection.CommandSurfaceObservation(qualifiedName, profileID, displayCmd, canonicalArgs, err); tr != nil {
			return "", e.Rejections.settleReject(ctx, qualifiedName, profileID, canonicalArgs,
				toolrejection.CompleteFailureMetadata(tr, qualifiedName, owner))
		}
		if tr := toolrejection.ScopeObservation(profileID, tc.Turn.TurnSurfaceID, qualifiedName, toolrejection.PathFromToolArgs(canonicalArgs), err); tr != nil {
			return "", e.Rejections.settleReject(ctx, qualifiedName, profileID, canonicalArgs,
				toolrejection.CompleteFailureMetadata(tr, qualifiedName, owner))
		}
		ownerRef := tc.Invocation.Contract.Owner
		if tc.Effects.Out != nil && strings.TrimSpace(tc.Effects.Out.OwnerRef) != "" {
			ownerRef = tc.Effects.Out.OwnerRef
		}
		tr := toolrejection.OwnerFault(qualifiedName, ownerRef, err)
		if tr == nil {
			tr = toolrejection.OwnerFailure(qualifiedName, ownerRef, err)
		}
		if e.Rejections.blockPlane != nil {
			if ferr := e.Rejections.blockPlane.RejectObservation(ctx, qualifiedName, profileID, canonicalArgs, tr); ferr != nil {
				return out, ferr
			}
		}
		// Subsystem-owner output survives this failure.
		return out, e.Rejections.renderReject(tr)
	}
	observePostExecutionAuthorityEffectWEA(ctx, tc)
	return out, nil
}

func (e *Executor) validateInvocation(
	ctx context.Context,
	qualifiedName, profileID string,
	args map[string]any,
	tc *tools.ToolContext,
) *toolrejection.ToolReject {
	if _, registered := e.definitionFor(qualifiedName); !registered {
		if reject := tools.CommandOperationReject(qualifiedName); reject != nil {
			return reject
		}
	}
	filter := platform.ToolFilter{ProfileID: profileID, ToolAccess: tc.Turn.ToolAccess}
	if reject := tools.ValidateCallArguments(qualifiedName, args, e.Metadata.invocationArgsSchema(ctx, tc.Identity.SessionID, qualifiedName, filter), *tc); reject != nil {
		return reject
	}
	if tc.Source.AskMode {
		if reject := tools.AskModeCommandFieldReject(qualifiedName, args); reject != nil {
			stampAskModeRejectState(ctx, *tc, reject)
			return reject
		}
	}
	if reject := toolcommand.ArgvShapeReject(qualifiedName, args); reject != nil {
		return reject
	}
	if qualifiedName == "command" {
		if reject := validateCommandCaptureArgs(args); reject != nil {
			return reject
		}
		plan, parseErr := commandsurface.ParsePlan(args)
		if parseErr == nil && hasCommandCaptureFlag(args, "terminal_capture") {
			parseErr = validateTerminalCapturePlan(plan)
		}
		if reject := toolcommand.ArgvShapeObservation(qualifiedName, parseErr); reject != nil {
			return reject
		}
		if reject := toolrejection.CommandSurfaceObservation(qualifiedName, profileID, commandsurface.PrimaryCommandLine(args, nil), args, parseErr); reject != nil {
			return reject
		}
	}
	// Freeze the registry contract when the caller did not lease one.
	// Dynamic tools are absent from the compiled catalog.
	if strings.TrimSpace(tc.Invocation.Contract.Owner) == "" {
		def, ok := e.definitionFor(qualifiedName)
		if !ok {
			return &toolrejection.ToolReject{
				Code:         toolrejection.ToolOwnerFailedCode,
				FailureClass: api.FailureClassOwnerError,
				Data: map[string]any{
					"tool":   qualifiedName,
					"reason": "no registered definition to freeze for dispatch",
				},
			}
		}
		tc.Invocation.Contract = def.Contract
	}
	if reject := capabilityrequest.ValidateCapabilityContract(qualifiedName, tc.Invocation.Contract, args); reject != nil {
		return reject
	}
	if rawSaveAs, hasSaveAs, err := tools.SaveAsArg(args); err != nil {
		if reject := toolrejection.AsToolReject(err); reject != nil {
			return reject
		}
		return toolrejection.AsToolReject(tools.MapSaveAsReject(rawSaveAs, err))
	} else if hasSaveAs {
		if _, err := scratchexport.BuildDestinationEffect(qualifiedName, rawSaveAs); err != nil {
			return toolrejection.AsToolReject(tools.MapSaveAsReject(rawSaveAs, err))
		}
	}
	return tools.ValidateCapabilityPathAuthority(args, tc.Host.SessionScratchDir, tc.Host.SessionOutputDir)
}

func stampAskModeRejectState(ctx context.Context, tc tools.ToolContext, reject *toolrejection.ToolReject) {
	if reject == nil {
		return
	}
	if reject.Data == nil {
		reject.Data = map[string]any{}
	}
	chatMode, chatOK := hostctx.RoundMode(ctx, tc.ChatSessionID())
	sessMode, sessOK := hostctx.RoundMode(ctx, tc.Identity.SessionID)
	if (chatOK && chatMode == api.SessionModeAgent) || (sessOK && sessMode == api.SessionModeAgent) {
		reject.Data[commandsurface.RejectSessionMode] = string(api.SessionModeAgent)
		reject.Data["mode_denied"] = true
	}
}

func hasCommandCaptureFlag(args map[string]any, key string) bool {
	value, exists := args[key]
	return exists && value != nil && value != false && value != ""
}

func validateCommandCaptureArgs(args map[string]any) *toolrejection.ToolReject {
	if hasCommandCaptureFlag(args, "terminal_capture") {
		for _, key := range []string{"snapshot_capture", "progress_update", "pipeline", "stdin", "stdin_from", "stdout_to", "stderr_to", "background"} {
			if hasCommandCaptureFlag(args, key) {
				return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "terminal_capture_incompatible", "field": key})
			}
		}
	}
	if hasCommandCaptureFlag(args, "snapshot_capture") {
		for _, key := range []string{"terminal_capture", "progress_update", "pipeline", "stdin", "stdin_from", "stdout_to", "stderr_to", "background"} {
			if hasCommandCaptureFlag(args, key) {
				return toolrejection.RejectInvalidArguments("TOOL_ARGS_INVALID", map[string]any{"reason": "snapshot_capture_incompatible", "field": key})
			}
		}
	}
	return nil
}

func validateTerminalCapturePlan(plan commandsurface.Plan) error {
	if len(plan.Stages) != 1 {
		return commandsurface.ErrSequenceUnsupported
	}
	if !plan.Stages[0].Streams.Terminal() {
		return &argv.RedirectionError{Issue: argv.IssueSurfaceUnsupported, Operator: argv.RenderRedirects(plan.Stages[0].Redirects)}
	}
	return nil
}

// definitionFor reads the registry snapshot dispatch will run.
func (e *Executor) definitionFor(qualifiedName string) (tools.Definition, bool) {
	if e == nil || e.Metadata.registry == nil {
		return tools.Definition{}, false
	}
	return e.Metadata.registry.Definition(qualifiedName)
}

func (e *Executor) prepareWorkerBranch(ctx context.Context, tool, profileID string, args map[string]any, tc tools.ToolContext) (tools.ToolContext, error) {
	prepared, err := e.ensureWorkerBranchIfNeeded(ctx, tool, tc)
	if err == nil {
		return prepared, nil
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil {
		reject = &toolrejection.ToolReject{Code: "WORKER_BRANCH_CLAIM_FAILED", Data: map[string]any{"tool": tool, "reason": err.Error()}}
	}
	reject = toolrejection.CompleteFailureMetadata(reject, tool, tc.Invocation.Contract.Owner)
	return tc, e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
}

func (e *Executor) ensureWorkerBranchIfNeeded(ctx context.Context, tool string, tc tools.ToolContext) (tools.ToolContext, error) {
	if !tools.RequiresWorkerBranch(tool) {
		return tc, nil
	}
	if strings.TrimSpace(tc.Identity.WorkerJobID) == "" || strings.TrimSpace(tc.Source.WorkerBranchRoot) != "" {
		return tc, nil
	}
	if tc.Source.WorkerCoord == nil {
		return tc, &toolrejection.ToolReject{
			Code: "WORKER_BRANCH_CLAIM_FAILED",
			Data: map[string]any{"tool": tool, "reason": "worker branch coordinator not configured"},
		}
	}
	return tc.Source.WorkerCoord.EnsureBranch(ctx, tc)
}

// invokeProgramEntry validates only the command envelope against its schema
// (TOOL_ARGS_INVALID with native-channel repair) and hands the program to its
// entry. The entry validates the whole program before any effect; each reached
// child then passes the full per-operation boundary through InvokeNative.
func (e *Executor) invokeProgramEntry(ctx context.Context, tool, profileID string, args map[string]any, tc tools.ToolContext) (string, error) {
	if tc.Source.AskMode {
		if reject := tools.AskModeCommandFieldReject(tool, args); reject != nil {
			stampAskModeRejectState(ctx, tc, reject)
			return "", e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
		}
	}
	filter := platform.ToolFilter{ProfileID: profileID, ToolAccess: tc.Turn.ToolAccess}
	if reject := tools.ValidateCallArguments(tool, args, e.Metadata.invocationArgsSchema(ctx, tc.Identity.SessionID, tool, filter), tc); reject != nil {
		if !toolreach.FromContext(ctx).Known() && turnReachKnown(tc) {
			ctx = toolreach.WithRequest(ctx, tools.TurnReach(tc))
		}
		return "", e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
	if reject, err := admitCredentialFiles(ctx, tool, tc); err != nil {
		return "", err
	} else if reject != nil {
		return "", e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, reject)
	}
	if strings.TrimSpace(tc.Invocation.Contract.Owner) == "" {
		if def, ok := e.definitionFor(tool); ok {
			tc.Invocation.Contract = def.Contract
		}
	}
	var secretBindings map[string]string
	if e.Secrets != nil {
		var (
			loadOnce sync.Once
			loaded   map[string]string
			loadErr  error
		)
		loader := func() (map[string]string, error) {
			loadOnce.Do(func() {
				loaded, loadErr = e.Secrets.SecretBindings(ctx, tc.Identity.ProjectID, tc.ChatSessionID())
			})
			return loaded, loadErr
		}
		ctx = WithSecretBindingLoader(ctx, loader)
		if _, hasSecretUse := args["secret_use"]; hasSecretUse {
			var bindErr error
			secretBindings, bindErr = loader()
			if bindErr != nil {
				return "", bindErr
			}
			ctx = WithSecretBindings(ctx, secretBindings)
		}
	}
	secretUse, parseErr := parseSecretUseWithBindings(tool, tc.Invocation.Contract, args, secretBindings)
	if parseErr != nil {
		return "", e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolrejection.AsToolReject(parseErr))
	}
	ctx = withSecretUse(ctx, secretUse)
	if err := e.admitProgramEntryProfile(ctx, tool, profileID, args, tc); err != nil {
		return "", err
	}
	if err := e.Boundary.rejectRetiredScratchOperands(ctx, tool, profileID, args); err != nil {
		return "", err
	}
	if err := e.Boundary.rejectRetiredFolderVariables(ctx, tool, profileID, args, tc); err != nil {
		return "", err
	}
	var err error
	tc, err = e.prepareWorkerBranch(ctx, tool, profileID, args, tc)
	if err != nil {
		return "", err
	}
	tc.Files.FileChangeReview = e.Boundary.fileChangeReviewer(tool, args, tc)
	tc.Invocation.EntryTool = tool
	ctx = egressgate.WithReviewedRecipients(ctx)
	out, err := e.Metadata.registry.Run(ctx, tool, args, tc)
	if tr := toolrejection.AsToolReject(err); tr != nil {
		return out, e.Rejections.settleReject(ctx, tool, profileID, args, toolrejection.CompleteFailureMetadata(tr, tool, tc.Invocation.Contract.Owner))
	}
	return out, err
}

func (e *Executor) admitProgramEntryProfile(ctx context.Context, tool, profileID string, args map[string]any, tc tools.ToolContext) error {
	if e == nil || e.Metadata == nil || e.Metadata.policy == nil {
		return nil
	}
	policyEval := platform.PolicyContext{
		ProfileID:  profileID,
		ToolAccess: tc.Turn.ToolAccess,
		ToolName:   tool,
		ToolArgs:   args,
	}
	var (
		decision *platform.PolicyDecision
		err      error
	)
	if approvalPolicy, ok := e.Metadata.policy.(*ApprovalPolicyEngine); ok {
		decision, err = approvalPolicy.EvaluateForList(ctx, policyEval)
	} else {
		decision, err = e.Metadata.policy.Evaluate(ctx, policyEval)
	}
	if err != nil {
		return err
	}
	if decision != nil && decision.Blocked {
		e.Approvals.recordToolDenied(ctx, policyEval, decision, decision.Approval)
		return e.Rejections.rejectBeforeInvoke(ctx, tool, profileID, args, toolprofiles.PolicyBlockReject(decision, tool, profileID))
	}
	return nil
}
