package toolexecution

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type capabilityReviewRootsKey struct{}
type capabilityReviewSecretKey struct{}

// Secret targets remain available until every capability replays the held subject.
func approveCapabilitySecretPermission(ctx context.Context, tc tools.ToolContext, permission *hitl.SecretPermission) {
	if !hitl.HasPreparedApprovalAnswers(ctx) {
		approveSecretPermission(tc.Effects.Secrets, permission)
	}
}

// Reviews prepare together; execution preflight uses committed grants and answers.
func (e *Executor) reviewInvocationCapabilities(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext) (context.Context, error) {
	request, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return ctx, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if request == nil || (len(request.ReadPaths) < 2 && len(request.WriteRoots) < 2 && !multipleCapabilityFamilies(request)) {
		return ctx, nil
	}
	permission, err := e.Secrets.prepareSecretPermission(ctx, tool, args, tc)
	if err != nil {
		return ctx, err
	}
	reviews, err := e.prepareInvocationCapabilities(hitl.WithApprovalPreparation(ctx), tool, args, tc, request)
	if err != nil || len(reviews) == 0 {
		return ctx, err
	}
	confReq := e.Boundary.actionConfineRequest(ctx, tc)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			NativeInputs: tc.Invocation.NativeInputs,
			Tool:         tool,
			Args:         args,
			ToolCallID:   tc.Identity.ToolCallID,
			ActionID:     tc.EffectActionID(),
		},
		Presentation: hitl.ActionPresentation{
			Command: commandsurface.PrimaryCommandLine(args, nil),
		},
		Scope: hitl.ActionScope{
			ProjectID:         tc.Identity.ProjectID,
			ProjectDir:        tc.ActiveRootPath(),
			SessionID:         tc.Identity.SessionID,
			RootSessionID:     tc.ChatSessionID(),
			GrantedWriteRoots: append([]string(nil), confReq.GrantedWriteRoots...),
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForRequest(confReq),
		},
		Resources: hitl.ActionResources{
			HostResources:        append([]string(nil), tc.Host.HostResources...),
			HostResourceFamilies: append([]string(nil), tc.Host.HostResourceFamilies...),
		},
	}
	plan, decision, err := hitl.ComposeCapabilityApprovals(action, reviews)
	if len(reviews) == 1 {
		action = *reviews[0].Request.ProposedAction
		plan, decision, err = reviews[0].Request.ApprovalPlan, reviews[0].Request.Decision, nil
	}
	if err != nil {
		if errors.Is(err, hitl.ErrNoCommonApprovalDuration) {
			return ctx, nil
		}
		return ctx, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, toolrejection.ApprovalPlanInvalid())
	}
	secretIncluded := slices.ContainsFunc(plan.Subject.Targets, func(target hitl.ApprovalTarget) bool { return target.Kind == api.ApprovalTargetKindSecret })
	final, err := e.Approvals.raiseAndWaitToolApproval(ctx, toolApprovalRaise{
		Action: action, Plan: plan, Decision: decision, Title: plan.Subject.Title,
		ToolCallID: tc.Identity.ToolCallID, ProjectID: tc.Identity.ProjectID,
		SkipGrantOfferAutofill: true,
		ApprovalMatches:        plan.Presentation.ApprovalRules, Detection: plan.Presentation.Detection,
		ConsequenceBand: api.ConsequenceBand(plan.Presentation.ConsequenceBand),
		ConsequenceCode: api.ConsequenceCode(plan.Presentation.ConsequenceCode),
		ReviewKeys:      hitl.PreparedReviewKeys(reviews),
		CoalesceKey:     hitl.CapabilityApprovalKey(action, plan).String(),
		SecretScreenHit: secretIncluded,
	})
	if err != nil {
		return ctx, err
	}
	ctx = hitl.WithPreparedApprovalAnswer(ctx, reviews, final)
	if !hitl.CheckpointAuthorizes(final) {
		denialCode, denialPath := capabilityReviewDenialCodeAndPath(plan)
		var reject *toolrejection.ToolReject
		if final != nil && final.Status == hitl.DecisionStatusRejected && final.ResolvedBy != authzledger.ResolvedByHuman {
			reject = approvalRefusalReject(denialCode, isolation.PathDenialNonHumanRejected, final.ResolvedBy, "")
		} else {
			reject = isolationCheckpointReject(denialCode, final)
		}
		if denialPath != "" {
			if reject.Data == nil {
				reject.Data = map[string]any{}
			}
			reject.Data["path"] = denialPath
			reject.Data["tool"] = tool
		}
		return ctx, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if secretIncluded {
		ctx = context.WithValue(ctx, capabilityReviewSecretKey{}, permission)
	}
	return ctx, nil
}

// capabilityTargetDenial is the refusal a declined capability card reports for
// a target kind; withPath also names the target's label.
type capabilityTargetDenial struct {
	code     policycode.Code
	withPath bool
}

// capabilityTargetDenials covers every approval target kind; a kind with no
// capability refusal of its own maps to the zero value.
var capabilityTargetDenials = map[api.ApprovalTargetKind]capabilityTargetDenial{
	api.ApprovalTargetKindWriteRoot:         {policycode.SandboxWriteRootDenied, true},
	api.ApprovalTargetKindCredentialFile:    {policycode.SandboxWriteRootDenied, true},
	api.ApprovalTargetKindKeyMaterial:       {policycode.SandboxWriteRootDenied, true},
	api.ApprovalTargetKindReadPath:          {policycode.SandboxReadPathDenied, true},
	api.ApprovalTargetKindSocket:            {policycode.SandboxSocketPathDenied, true},
	api.ApprovalTargetKindProcessControl:    {policycode.SandboxExecutionCapabilityDenied, false},
	api.ApprovalTargetKindCredentialStore:   {policycode.SandboxExecutionCapabilityDenied, false},
	api.ApprovalTargetKindHostExecution:     {policycode.SandboxExecutionCapabilityDenied, false},
	api.ApprovalTargetKindDirectIP:          {policycode.SandboxDirectIpDenied, false},
	api.ApprovalTargetKindLocalListen:       {policycode.SandboxLocalNetworkDenied, false},
	api.ApprovalTargetKindLoopbackConnect:   {policycode.SandboxLocalNetworkDenied, false},
	api.ApprovalTargetKindAction:            {},
	api.ApprovalTargetKindPackage:           {},
	api.ApprovalTargetKindDestination:       {},
	api.ApprovalTargetKindSecret:            {},
	api.ApprovalTargetKindProcessInventory:  {},
	api.ApprovalTargetKindProcess:           {},
	api.ApprovalTargetKindControlPlaneRead:  {},
	api.ApprovalTargetKindControlPlaneWrite: {},
}

func capabilityReviewDenialCodeAndPath(plan *hitl.ApprovalPlan) (policycode.Code, string) {
	if plan == nil {
		return policycode.SandboxApprovalUnavailable, ""
	}
	for _, target := range plan.Subject.Targets {
		denial := capabilityTargetDenials[target.Kind]
		if denial.code.IsZero() {
			continue
		}
		if denial.withPath {
			return denial.code, strings.TrimSpace(target.Label)
		}
		return denial.code, ""
	}
	return policycode.SandboxApprovalUnavailable, ""
}

func multipleCapabilityFamilies(request *capabilityrequest.CapabilityRequest) bool {
	if request == nil {
		return false
	}
	count := 0
	for _, present := range []bool{
		len(request.WriteRoots) > 0, len(request.ReadPaths) > 0, len(request.SocketPaths) > 0,
		request.ProcessControl || request.HostExecution, request.CredentialStore, request.DirectIP != nil, request.LocalListen != nil || request.LoopbackConnect != nil,
	} {
		if present {
			count++
		}
	}
	return count > 1
}

func (e *Executor) prepareInvocationCapabilities(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, request *capabilityrequest.CapabilityRequest) ([]*hitl.PreparedApproval, error) {
	var reviews []*hitl.PreparedApproval
	collect := func(err error) error {
		var review *hitl.PreparedApproval
		if errors.As(err, &review) {
			reviews = append(reviews, review)
			return nil
		}
		return err
	}
	if tc.Invocation.Contract.Supports(toolcontract.CapabilityWriteRoot) {
		for _, root := range request.WriteRoots {
			if err := collect(e.Boundary.preflightWriteRootPath(ctx, tool, args, &tc, root)); err != nil {
				return nil, err
			}
		}
		// Predicted roots belong only to review preparation.
		if len(reviews) > 0 {
			ctx = context.WithValue(ctx, capabilityReviewRootsKey{}, request.WriteRoots)
		}
	}
	if tc.Invocation.Contract.Supports(toolcontract.CapabilityReadPath) {
		for _, path := range request.ReadPaths {
			if err := collect(e.Boundary.authorizeReadPath(ctx, tool, args, &tc, path)); err != nil {
				return nil, err
			}
		}
	}
	if e.Boundary.sessionReadOverlay != nil {
		tc.Files.SessionReadPaths = append([]string(nil), e.Boundary.sessionReadOverlay(ctx, tc.Identity.SessionID, tc.Identity.ParentSessionID)...)
	}
	tc.Files.SessionReadPaths = append(tc.Files.SessionReadPaths, request.ReadPaths...)
	sockets, err := e.Capabilities.preflightSocketCapability(ctx, tool, args, tc)
	if err := collect(err); err != nil {
		return nil, err
	}
	if sockets != nil {
		tc.Socket.SocketGrants = sockets.SocketGrants
		tc.Socket.AuthorizedSocketDigests = sockets.AuthorizedSocketDigests
	}
	// Socket reviews can also cover the requested direct-IP authority.
	if !reviewsCoverDirectIP(reviews) {
		_, err := e.Capabilities.preflightDirectIPCapability(ctx, tool, args, tc, false)
		if err := collect(err); err != nil {
			return nil, err
		}
	}
	tc.Direct.DirectIPRequested = request.DirectIP != nil
	if request.DirectIP != nil {
		tc.Direct.DirectIPDeclared = append([]string(nil), request.DirectIP.DeclaredDestinations...)
	}
	e.Boundary.applySessionListenGrant(ctx, &tc)
	e.Boundary.applySessionLoopbackGrant(ctx, &tc)
	if e.Capabilities.localNetworkGate == nil {
		_, err = e.Capabilities.preflightLocalListenCapability(ctx, tool, args, tc)
		if err := collect(err); err != nil {
			return nil, err
		}
		_, err = e.Capabilities.preflightLoopbackConnectCapability(ctx, tool, args, tc)
		if err := collect(err); err != nil {
			return nil, err
		}
		predictExecutionReviewCapabilities(&tc, request)
		for _, err := range e.Process.reviewExecutionCapabilities(ctx, tool, args, &tc) {
			if err := collect(err); err != nil {
				return nil, err
			}
		}
		return reviews, nil
	}
	_, _, err = e.Capabilities.preflightLocalNetworkCapability(ctx, tool, args, tc)
	if err := collect(err); err != nil {
		return nil, err
	}
	predictExecutionReviewCapabilities(&tc, request)
	for _, err := range e.Process.reviewExecutionCapabilities(ctx, tool, args, &tc) {
		if err := collect(err); err != nil {
			return nil, err
		}
	}
	return reviews, nil
}

func reviewsCoverDirectIP(reviews []*hitl.PreparedApproval) bool {
	for _, review := range reviews {
		for _, target := range review.Request.ApprovalPlan.Subject.Targets {
			if target.Kind == api.ApprovalTargetKindDirectIP {
				return true
			}
		}
	}
	return false
}

// These facts exist only while preparing a combined card, never as launch authority.
func predictExecutionReviewCapabilities(tc *tools.ToolContext, request *capabilityrequest.CapabilityRequest) {
	if request.LocalListen != nil {
		tc.Local.LocalListenGranted = true
		if len(request.LocalListen.Ports) > 0 {
			tc.Local.LocalListenPorts = request.LocalListen.Ports
		}
		if request.DirectIP != nil {
			tc.Local.LocalListenPorts = nil
		}
	}
	if request.LoopbackConnect != nil {
		tc.Local.LoopbackConnectGranted = true
		if len(request.LoopbackConnect.Ports) > 0 {
			tc.Local.LoopbackConnectPorts = request.LoopbackConnect.Ports
		}
		if request.DirectIP != nil {
			tc.Local.LoopbackConnectPorts = nil
		}
	}
	if len(request.SocketPaths) > 0 && len(tc.Socket.SocketGrants) == 0 {
		grants, reject := capabilityrequest.ResolveCapabilitySockets(request)
		if reject == nil {
			tc.Socket.SocketGrants = grants
		}
	}
}
