package toolexecution

import (
	"context"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *ProcessAuthority) preflightExecutionCapability(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	for _, err := range e.reviewExecutionCapabilities(ctx, tool, args, tc) {
		if err != nil {
			return err
		}
	}
	return nil
}

func (e *ProcessAuthority) reviewExecutionCapabilities(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) []error {
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return []error{reject}
	}
	if request == nil || (!request.ProcessControl && !request.CredentialStore && !request.HostExecution) {
		return nil
	}
	tc.Execution.ProcessControl, tc.Execution.CredentialStore, tc.Execution.HostExecution = request.ProcessControl, request.CredentialStore, request.HostExecution
	fullReq, errs := e.reviewLaunch(ctx, tool, args, tc, nil)
	if len(errs) > 0 {
		allPrepared := hitl.ApprovalPreparing(ctx) && !slices.ContainsFunc(errs, func(err error) bool { return !hitl.IsPreparedApproval(err) })
		if allPrepared {
			tc.StampExecutionApproval(args, fullReq)
		}
		return errs
	}
	tc.StampExecutionApproval(args, fullReq)
	return nil
}

// reviewChangedLaunch asks again when a step of an allowed call would reach
// more than the person has answered for. The new answer holds for the steps
// that follow.
func (e *ProcessAuthority) reviewChangedLaunch(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext) error {
	return tc.ReviewLaunch(ctx, e.Boundary.actionConfineRequest(ctx, *tc), func(changes []hitl.LaunchChange) (confine.Request, error) {
		launch, errs := e.reviewLaunch(ctx, tool, args, tc, changes)
		if len(errs) > 0 {
			return launch, errs[0]
		}
		return launch, nil
	})
}

// reviewLaunch asks for each execution capability that tc requests, against
// the boundary it returns. changes is what came to differ since an earlier yes.
func (e *ProcessAuthority) reviewLaunch(ctx context.Context, tool string, args map[string]any, tc *tools.ToolContext, changes []hitl.LaunchChange) (confine.Request, []error) {
	request := tc.Execution
	fullReq := e.Boundary.actionConfineRequest(ctx, *tc)
	fullAction := e.executionCapabilityAction(ctx, tool, args, *tc)
	if (request.ProcessControl || request.CredentialStore) && !fullAction.Execution.Contained.FSJailed {
		return fullReq, []error{&toolrejection.ToolReject{Code: policycode.SandboxExecutionBoundaryUnavailable}}
	}
	var errs []error
	// Review each requested authority independently against the full boundary.
	for _, axis := range [...]struct{ host, process, credentials bool }{
		{host: request.HostExecution},
		{process: request.ProcessControl},
		{credentials: request.CredentialStore},
	} {
		if !axis.host && !axis.process && !axis.credentials {
			continue
		}
		subTC := *tc
		subTC.Execution.HostExecution = axis.host
		subTC.Execution.ProcessControl = axis.process
		subTC.Execution.CredentialStore = axis.credentials
		action := e.executionCapabilityAction(ctx, tool, args, subTC)
		action.Execution.ExecutionBoundaryDigest = fullAction.Execution.ExecutionBoundaryDigest
		action.Execution.LaunchChanges = changes
		result, err := e.Approvals.evaluatePreSpawn(ctx, action)
		if err != nil {
			return fullReq, []error{err}
		}
		if result == nil {
			return fullReq, []error{&toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable}}
		}
		if result.Denied {
			return fullReq, []error{e.Approvals.rejectBoundaryPolicyDeny(ctx, tool, args, subTC, result)}
		}
		if result.Required() {
			if err := e.awaitExecutionCapability(ctx, action, subTC, result); err != nil {
				errs = append(errs, err)
				if !hitl.IsPreparedApproval(err) {
					return fullReq, errs
				}
				tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, result.FileAccess...)
				tc.RecordCurrentActionReview(args, fullReq, fullAction, result)
				continue
			}
			tc.Files.ApprovedFileAccess = append(tc.Files.ApprovedFileAccess, result.FileAccess...)
			tc.RecordCurrentActionReview(args, fullReq, fullAction, result)
		}
	}
	return fullReq, errs
}

func (e *ProcessAuthority) executionCapabilityAction(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) hitl.ProposedAction {
	request := e.Boundary.actionConfineRequest(ctx, tc)
	action := proposedActionFromPolicy(e.Boundary.preInvokePolicyContext(tool, tc.ProfileID(), args, tc, request))
	action.Execution.ExecutionBoundaryDigest = tools.ExecutionBoundaryDigest(request)
	action.Presentation.Command = commandsurface.PrimaryCommandLine(args, nil)
	return action
}

// CapabilityStandings reports where the session stands on every
// capability_request field, by the policy that would answer a request.
// offered are the fields this agent's process tools accept.
func (e *ProcessAuthority) CapabilityStandings(ctx context.Context, tc tools.ToolContext, offered []string) ([]capabilitygrants.Standing, error) {
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	sandboxed := tc
	sandboxed.Execution.HostExecution = false
	call := capabilitygrants.Call{
		Confined:      e.executionCapabilityAction(ctx, "command", map[string]any{}, sandboxed).Execution.Contained.FSJailed,
		Request:       e.Boundary.actionConfineRequest(ctx, tc),
		HostResources: len(tc.Host.HostResources) > 0, HostProcesses: tc.ObservesHostProcesses(),
		Offered: offered,
	}
	if approvals := e.Approvals.approvalGate; approvals != nil {
		call.Live = capabilitygrants.LiveScopes(approvals.ListGrants(tc.ChatSessionID()), tc.Identity.ProjectID, time.Now())
	}
	return call.Standings(func(capability toolcontract.Capability) (*hitl.ApprovalResult, error) {
		return e.executionVerdict(ctx, tc, capability)
	})
}

// executionVerdict is policy's answer to a command that requests one
// capability, or nil for a field whose answer needs a target.
func (e *ProcessAuthority) executionVerdict(ctx context.Context, tc tools.ToolContext, capability toolcontract.Capability) (*hitl.ApprovalResult, error) {
	if capability == toolcontract.CapabilityDirectIP {
		return e.Capabilities.directIPVerdict(ctx, tc)
	}
	tc.Execution.ProcessControl = capability == toolcontract.CapabilityProcessControl
	tc.Execution.CredentialStore = capability == toolcontract.CapabilityCredentialStore
	tc.Execution.HostExecution = capability == toolcontract.CapabilityHostExecution
	if !tc.Execution.ProcessControl && !tc.Execution.CredentialStore && !tc.Execution.HostExecution {
		return nil, nil
	}
	return e.Approvals.evaluatePreSpawn(ctx, e.executionCapabilityAction(ctx, "command", map[string]any{}, tc))
}

func (e *ProcessAuthority) awaitExecutionCapability(ctx context.Context, action hitl.ProposedAction, tc tools.ToolContext, result *hitl.ApprovalResult) error {
	subject, targetKind, title, impact, consequence := executionCapabilityCopy(tc.Execution.HostExecution, tc.Execution.CredentialStore && !tc.Execution.ProcessControl)
	targets := []hitl.ApprovalTarget{{Kind: targetKind, Label: action.Presentation.Command}}
	who := hitl.WhoAgentCommand
	if action.Execution.ProcessAccess != "" {
		subject = hitl.ApprovalSubjectAction
		who = hitl.WhoAgentAction
		title, impact, consequence = hitl.ProcessSignalTitle, hitl.ProcessSignalWhat, hitl.ProcessSignalIfWrong
		targets = action.Execution.ProcessTargets
		if action.Execution.ProcessAccess == gate.ProcessAccessList {
			title, impact, consequence = hitl.ProcessListTitle, hitl.ProcessListWhat, hitl.ProcessListIfWrong
		} else {
			subject = hitl.ApprovalSubjectActionSet
		}
	}
	once := hitl.CurrentActionOption()
	if action.Execution.ProcessAccess == gate.ProcessAccessList {
		once.Coverage, once.ReaskWhen = hitl.CoverageRestOfThisCall, hitl.ReaskWhenCallRunsAgain
	}
	if changed := hitl.LaunchChangeText(action.Execution.LaunchChanges); changed != "" {
		impact = changed + " " + impact
	}
	options := []hitl.ApprovalOption{once}
	offers, err := e.Approvals.grantOffers(action, result)
	if err != nil {
		return err
	}
	for _, offer := range offers {
		options = append(options, hitl.GrantOption(offer))
	}
	options = append(options, e.Approvals.quietOptionsFor(action, result.Decision)...)
	primary, cited, reasons := hitl.PresentDecision(result.Decision)
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: subject, Title: title, Targets: targets,
	}, hitl.ApprovalPresentation{
		Action: title, Tool: action.Invocation.Tool, Command: action.Presentation.Command,
		Impact: impact, Who: who, IfWrong: consequence,
		AllowLine: hitl.ExecutionAllowLine,
		Gate:      primary, Cited: cited, Detection: detectionOf(result), GrantDelta: result.GrantDelta,
		ApprovalRules: approvalRuleMatches(result),
	}, reasons, options, hitl.FaceContext{})
	if err != nil {
		return toolrejection.ApprovalPlanInvalid()
	}
	permission, err := e.Secrets.prepareSecretPermission(ctx, action.Invocation.Tool, action.Invocation.Args, tc)
	if err != nil {
		return err
	}
	plan, err = hitl.ComposeSecretPermission(plan, action, permission, hitl.FaceContext{})
	if err != nil {
		return toolrejection.ApprovalPlanInvalid()
	}
	final, err := e.Approvals.raiseAndWaitToolApproval(ctx, toolApprovalRaise{
		Action: action, Plan: plan, Title: title, ToolCallID: tc.Identity.ToolCallID, ProjectID: tc.Identity.ProjectID,
		Decision: result.Decision, Detection: detectionOf(result), ApprovalMatches: approvalRuleMatches(result),
		SkipGrantOfferAutofill: true, SecretScreenHit: permission != nil,
		CoalesceKey: permission.Key(hitl.GrantKey(action).String()),
		GrantOffers: offers,
	})
	if err != nil {
		return err
	}
	if !hitl.CheckpointAuthorizes(final) {
		return isolationCheckpointReject(policycode.SandboxExecutionCapabilityDenied, final)
	}
	approveCapabilitySecretPermission(ctx, tc, permission)
	return nil
}

func executionCapabilityCopy(host, credentialStore bool) (hitl.ApprovalSubjectKind, api.ApprovalTargetKind, string, string, string) {
	if host {
		return hitl.ApprovalSubjectHostExecution, api.ApprovalTargetKindHostExecution, hitl.HostExecutionTitle, hitl.HostExecutionWhat, hitl.HostExecutionIfWrong
	}
	if credentialStore {
		return hitl.ApprovalSubjectCredentialStore, api.ApprovalTargetKindCredentialStore, hitl.CredentialStoreTitle, hitl.CredentialStoreWhat, hitl.CredentialStoreIfWrong
	}
	return hitl.ApprovalSubjectProcessControl, api.ApprovalTargetKindProcessControl, hitl.ProcessControlTitle, hitl.ProcessControlWhat, hitl.ProcessControlIfWrong
}
