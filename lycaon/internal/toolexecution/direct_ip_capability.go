package toolexecution

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/identitykey"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// directIPCapabilityPreflightResult is the executor-facing outcome of direct-IP preflight.
type directIPCapabilityPreflightResult struct {
	Requested         bool
	Declared          []string
	ActionDigest      string
	RequestDigest     string
	ConfineDigest     string
	Authorized        bool
	ApprovalSatisfied bool
	ReviewedAction    hitl.ProposedAction
	ReviewedApproval  *hitl.ApprovalResult
}

// directIPApprovalReview is the shared direct-network approval input.
type directIPApprovalReview struct {
	Action hitl.ProposedAction
	Lease  hitl.DirectIPLease
}

func (e *Capabilities) buildDirectIPApprovalReview(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, declared []string) directIPApprovalReview {
	action, lease := DirectIPReview(tool, args, tc, declared, e.Boundary.overlayWriteRoots(ctx, tc))
	return directIPApprovalReview{Action: action, Lease: lease}
}

// DirectIPReview is the exact-action identity a direct-IP card and lease share.
func DirectIPReview(tool string, args map[string]any, tc tools.ToolContext, declared, overlayWriteRoots []string) (hitl.ProposedAction, hitl.DirectIPLease) {
	confInputs := tools.ActionConfineInputsForContext(tc, overlayWriteRoots)
	confInputs.DirectIP = true
	confInputs.DirectIPDeclared = declared
	confInputs.SocksProxyEnv = false
	contained := hitl.ContainedForAction(confInputs)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			NativeInputs:  tc.Invocation.NativeInputs,
			Tool:          tool,
			Args:          args,
			Files:         filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation),
			ResolvedFiles: ResolvedApprovalFiles(tool, args, tc),
			Places:        approvalPlaces(tool, args, tc, nil),
			ActionID:      tc.EffectActionID(),
		},
		Presentation: hitl.ActionPresentation{
			Command: commandsurface.PrimaryCommandLine(args, nil),
		},
		Scope: tc.ApprovalScope(),
		Sockets: hitl.ActionSockets{
			SocketGrants:            append([]confine.SocketGrant(nil), tc.Socket.SocketGrants...),
			SocketScopes:            maps.Clone(tc.Socket.SocketScopes),
			AuthorizedSocketDigests: append([]string(nil), tc.Socket.AuthorizedSocketDigests...),
		},
		Execution: hitl.ActionExecution{
			Contained: contained,
		},
		Egress: hitl.ActionEgress{
			DirectIPRequested:    true,
			Visibility:           hitl.DirectIPVisibilityUnobserved,
			DeclaredDestinations: append([]string(nil), declared...),
		},
		Resources: hitl.ActionResources{
			HostResources:        append([]string(nil), tc.Host.HostResources...),
			HostResourceFamilies: append([]string(nil), tc.Host.HostResourceFamilies...),
		},
	}
	lease := hitl.DirectIPLease{
		ActionDigest:          hitl.GrantKey(action).String(),
		RequestDigest:         directIPRequestDigest(declared),
		ConfinementDigest:     directIPConfinementDigest(contained),
		ChatConfinementDigest: hitl.DirectIPChatConfinementDigest(contained.Roots, contained.Egress),
		DeclaredDestinations:  append([]string(nil), declared...),
		CommandSummary:        action.Presentation.Command,
	}
	return action, lease
}

// SetDirectIPCapabilityRuntime wires one-action direct-IP permits.
func (e *Capabilities) SetDirectIPCapabilityRuntime(rt tools.DirectIPCapabilityRuntime) {
	if e != nil {
		e.directIPRuntime = rt
	}
}

// SetDirectIPLifecycleHook installs the optional lifecycle callback for capability audit surfaces.
func (e *Capabilities) SetDirectIPLifecycleHook(hook tools.DirectIPLifecycleHook) {
	if e != nil {
		e.directIPLifecycle = hook
	}
}

func (e *Capabilities) emitDirectIPLifecycle(ev tools.DirectIPLifecycleEvent) {
	if e == nil || e.directIPLifecycle == nil {
		return
	}
	ev.Visibility = hitl.DirectIPVisibilityUnobserved
	e.directIPLifecycle(ev)
}

func (e *Capabilities) preflightDirectIPCapability(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
	approvalAlreadySatisfied bool,
) (*directIPCapabilityPreflightResult, error) {
	if !tc.Invocation.Contract.Supports(toolcontract.CapabilityDirectIP) {
		return nil, nil
	}
	capReq, reject := capabilityrequest.ParseCapabilityRequest(args)
	if reject != nil {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, reject)
	}
	if capReq == nil || capReq.DirectIP == nil {
		return nil, nil
	}
	if tc.Local.SocksProxyEnv {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxSocksProxyInvalid, Data: map[string]any{
				"reason": "socks_proxy is incompatible with capability_request.direct_ip",
			}})
	}
	declared := append([]string(nil), capReq.DirectIP.DeclaredDestinations...)
	review := e.buildDirectIPApprovalReview(ctx, tool, args, tc, declared)
	action, lease := review.Action, review.Lease
	if !lease.Complete() {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, toolrejection.ApprovalPlanInvalid())
	}
	actionDigest := lease.ActionDigest
	requestDigest := lease.RequestDigest
	confineDigest := lease.ConfinementDigest
	e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
		Phase:                tools.DirectIPLifecycleRequested,
		SessionID:            tc.Identity.SessionID,
		ToolCallID:           tc.Identity.ToolCallID,
		ActionDigest:         actionDigest,
		DeclaredDestinations: declared,
		Background:           capabilityrequest.BoolArg(args, "background"),
	})
	if e.directIPRuntime != nil && e.directIPRuntime.Authorized(tc.PermitIdentity(), actionDigest) {
		e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
			Phase:                tools.DirectIPLifecycleApproved,
			SessionID:            tc.Identity.SessionID,
			ToolCallID:           tc.Identity.ToolCallID,
			ActionDigest:         actionDigest,
			AuthorizationSource:  authzledger.AuthorizationSourceHuman,
			DeclaredDestinations: declared,
			Background:           capabilityrequest.BoolArg(args, "background"),
		})
		return &directIPCapabilityPreflightResult{
			Requested:         true,
			Declared:          declared,
			ActionDigest:      actionDigest,
			RequestDigest:     requestDigest,
			ConfineDigest:     confineDigest,
			Authorized:        true,
			ApprovalSatisfied: true,
		}, nil
	}
	if e.approvalsDisabled != nil && e.approvalsDisabled(tc.ActiveRootPath()) {
		if e.directIPRuntime != nil {
			e.directIPRuntime.IssuePermit(tc.PermitIdentity(), actionDigest, requestDigest, confineDigest)
		}
		e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
			Phase:                tools.DirectIPLifecycleApproved,
			SessionID:            tc.Identity.SessionID,
			ToolCallID:           tc.Identity.ToolCallID,
			ActionDigest:         actionDigest,
			AuthorizationSource:  authzledger.AuthorizationSourceNeverAsk,
			DeclaredDestinations: declared,
			Background:           capabilityrequest.BoolArg(args, "background"),
		})
		return &directIPCapabilityPreflightResult{
			Requested:         true,
			Declared:          declared,
			ActionDigest:      actionDigest,
			RequestDigest:     requestDigest,
			ConfineDigest:     confineDigest,
			Authorized:        true,
			ApprovalSatisfied: true,
		}, nil
	}
	var approval *hitl.ApprovalResult
	if !approvalAlreadySatisfied {
		pre, err := e.Approvals.evaluatePreSpawn(ctx, action)
		if err != nil {
			return nil, err
		}
		if pre != nil && pre.Denied {
			return nil, e.Approvals.rejectBoundaryPolicyDeny(ctx, tool, args, tc, pre)
		}
		approval = pre
		// A chat lease answers direct networking only. Settling here skips the
		// policy stage, so any other reason on the action must reach its card.
		if directIPLeaseSettles(approval) && e.directIPLeaseCovers(action, lease) {
			e.issueLeasedDirectIPPermit(action, tc, lease)
			return &directIPCapabilityPreflightResult{
				Requested:         true,
				Declared:          declared,
				ActionDigest:      actionDigest,
				RequestDigest:     requestDigest,
				ConfineDigest:     confineDigest,
				Authorized:        true,
				ApprovalSatisfied: true,
			}, nil
		}
	}
	if err := e.awaitDirectIPCapability(ctx, action, lease, tc, approval); err != nil {
		return nil, e.Approvals.rejectApprovalErr(ctx, tool, tc.Identity.Agent, args, err)
	}
	authorized := e.directIPRuntime != nil && e.directIPRuntime.Authorized(tc.PermitIdentity(), actionDigest)
	if !authorized {
		return nil, e.Rejections.rejectBeforeInvoke(ctx, tool, tc.Identity.Agent, args, &toolrejection.ToolReject{
			Code: policycode.SandboxDirectIpAuthorizationChanged,
			Data: map[string]any{"reason": "approval did not install current-call direct network authority"},
		})
	}
	return &directIPCapabilityPreflightResult{
		Requested:         true,
		Declared:          declared,
		ActionDigest:      actionDigest,
		RequestDigest:     requestDigest,
		ConfineDigest:     confineDigest,
		Authorized:        true,
		ApprovalSatisfied: true,
		ReviewedAction:    action,
		ReviewedApproval:  approval,
	}, nil
}

// directIPVerdict is policy's answer to a command that requests direct network
// access. The destinations a request names are for display and decide nothing.
func (e *Capabilities) directIPVerdict(ctx context.Context, tc tools.ToolContext) (*hitl.ApprovalResult, error) {
	if e.approvalsDisabled != nil && e.approvalsDisabled(tc.ActiveRootPath()) {
		return &hitl.ApprovalResult{}, nil
	}
	review := e.buildDirectIPApprovalReview(ctx, "command", map[string]any{}, tc, nil)
	result, err := e.Approvals.evaluatePreSpawn(ctx, review.Action)
	if err != nil || result != nil && result.Denied || !directIPLeaseSettles(result) || !e.directIPLeaseCovers(review.Action, review.Lease) {
		return result, err
	}
	return &hitl.ApprovalResult{}, nil
}

// directIPLeaseSettles reports whether a chat lease may answer this gate result.
func directIPLeaseSettles(approval *hitl.ApprovalResult) bool {
	if approval == nil || approval.Decision == nil {
		return true
	}
	return approval.Decision.OnlyDirectIPChannel()
}

// directIPLeaseCovers reports whether a live chat lease matches this request.
func (e *Capabilities) directIPLeaseCovers(action hitl.ProposedAction, lease hitl.DirectIPLease) bool {
	return e.directIPRuntime != nil && lease.Complete() &&
		e.directIPRuntime.LeaseCovers(action.Scope.ChatSession(), lease)
}

// issueLeasedDirectIPPermit admits this call under the chat lease.
func (e *Capabilities) issueLeasedDirectIPPermit(action hitl.ProposedAction, tc tools.ToolContext, lease hitl.DirectIPLease) {
	e.directIPRuntime.IssuePermit(tc.PermitIdentity(), lease.ActionDigest, lease.RequestDigest, lease.ConfinementDigest)
	e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
		Phase:                tools.DirectIPLifecycleLeaseReused,
		SessionID:            action.Scope.SessionID,
		ToolCallID:           tc.Identity.ToolCallID,
		ActionDigest:         lease.ActionDigest,
		AuthorizationSource:  authzledger.AuthorizationSourceLease,
		DeclaredDestinations: lease.DeclaredDestinations,
		Background:           capabilityrequest.BoolArg(action.Invocation.Args, "background"),
	})
}

func (e *Capabilities) awaitDirectIPCapability(
	ctx context.Context,
	action hitl.ProposedAction,
	lease hitl.DirectIPLease,
	tc tools.ToolContext,
	approval *hitl.ApprovalResult,
) error {
	actionDigest, requestDigest := lease.ActionDigest, lease.RequestDigest
	declared := lease.DeclaredDestinations
	explanation := &hitl.ApprovalExplanation{
		What:      hitl.DirectIPWhat,
		Who:       hitl.WhoAgentCommand,
		IfWrong:   hitl.DirectIPIfWrong,
		AllowLine: hitl.DirectIPAllowLine,
	}
	payload := &hitl.DirectIPCapability{
		Visibility:           hitl.DirectIPVisibilityUnobserved,
		AFUnix:               hitl.DirectIPAFUnixExactGrantsOnly,
		DeclaredDestinations: append([]string(nil), declared...),
		ActionDigest:         actionDigest,
		CommandSummary:       action.Presentation.Command,
	}
	// Withheld reuse offers no grant rungs.
	var ladder, grantOffers []hitl.ApprovalGrantOffer
	title := "Run once with direct network access"
	if approval == nil || approval.Decision == nil || approval.Decision.Reuse().Offered() {
		ladder = capabilitygrants.DirectIPExecutionGrantOffers(action, lease)
		absorbed, err := e.Approvals.absorbedGrantOffers(action, approval)
		if err != nil {
			return err
		}
		grantOffers = append(append(grantOffers, ladder...), absorbed...)
		title = "Run with direct network access"
	}
	leaseForPermit := lease
	leaseForPermit.ActionDigest = actionDigest
	permit := hitl.DirectIPOnceGrantDelta(hitl.EffectPermitIdentity{
		SessionID:   action.Scope.SessionID,
		ToolCallID:  tc.Identity.ToolCallID,
		ExecutionID: tc.PermitIdentity().ExecutionID,
	}, leaseForPermit)
	options := []hitl.ApprovalOption{{
		ID: "approve_direct_ip_once", Kind: hitl.ApprovalOptionCurrentAction, Rung: hitl.ApprovalRungOnce,
		Title: hitl.TitleAllowOnce, Coverage: "only this exact direct-network action",
		ExpiresWhen: hitl.ExpiresAfterThisAction, ReaskWhen: hitl.ReaskWhenActionRunsAgain,
		DecisionAction: "approve",
		Authority:      []hitl.ApprovalAuthorityDelta{permit},
	}}
	for _, offer := range ladder {
		options = append(options, hitl.ContinuingLeaseOption(offer, permit))
	}
	for _, offer := range grantOffers[len(ladder):] {
		options = append(options, hitl.ContinuingLeaseOption(offer, permit))
	}
	primaryGate, cited, reasons := hitl.PresentDecision(approvalDecision(approval))
	options = append(options, e.Approvals.quietOptionsFor(action, approvalDecision(approval))...)
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectDirectIP, Title: title,
		Targets: []hitl.ApprovalTarget{{Kind: api.ApprovalTargetKindDirectIP, Label: DirectIPTargetLabel(action.Presentation.Command), Details: map[string]any{"declared_destinations": declared, "visibility": "unobserved"}}},
	}, hitl.ApprovalPresentation{
		Action: "Use direct network access", Tool: action.Invocation.Tool, Command: action.Presentation.Command,
		Impact: explanation.What, Who: explanation.Who, IfWrong: explanation.IfWrong, AllowLine: explanation.AllowLine,
		Gate: primaryGate, Cited: cited, GrantDelta: approvalGrantDelta(approval),
		Detection: detectionOf(approval),
	}, reasons, options, hitl.FaceContext{})
	if err != nil {
		// With networking turned off the action stays contained, so no gate asks and no card can be built.
		if primaryGate == "" && action.Execution.Contained.Egress == hitl.ContainedEgressDeny {
			return &toolrejection.ToolReject{
				Code: policycode.SandboxDirectIpDenied,
				Data: map[string]any{"reason": "outbound networking is turned off for this action"},
			}
		}
		reject := toolrejection.ApprovalPlanInvalid()
		reject.Data = map[string]any{"reason": err.Error()}
		return reject
	}
	permission, err := e.Secrets.prepareSecretPermission(ctx, action.Invocation.Tool, action.Invocation.Args, tc)
	if err != nil {
		return err
	}
	plan, err = hitl.ComposeSecretPermission(plan, action, permission, hitl.FaceContext{})
	if err != nil {
		reject := toolrejection.ApprovalPlanInvalid()
		reject.Data = map[string]any{"reason": err.Error()}
		return reject
	}
	coalesceKey, err := directIPCoalesceKey(actionDigest, requestDigest)
	if err != nil {
		return toolrejection.ApprovalPlanInvalid()
	}
	final, err := e.Approvals.raiseAndWaitToolApproval(ctx, toolApprovalRaise{
		Action:                 action,
		Plan:                   plan,
		SecretScreenHit:        permission != nil,
		Title:                  title,
		ToolCallID:             tc.Identity.ToolCallID,
		ProjectID:              tc.Identity.ProjectID,
		Explanation:            explanation,
		CoalesceKey:            permission.Key(coalesceKey.String()),
		Payload:                payload,
		SkipGrantOfferAutofill: true,
		ApprovalMatches:        approvalRuleMatches(approval),
		Decision:               approvalDecision(approval),
		Detection:              detectionOf(approval),
		GrantDelta:             approvalGrantDelta(approval),
		GrantOffers:            grantOffers,
	})
	if err != nil {
		return err
	}
	if hitl.CheckpointAuthorizes(final) {
		// An approval with no card (a live quiet) chose no option, so nothing
		// installed the once-permit the answer grants.
		if final.CheckpointID == "" && e.directIPRuntime != nil {
			e.directIPRuntime.IssuePermit(tc.PermitIdentity(), actionDigest, requestDigest, lease.ConfinementDigest)
		}
		approveCapabilitySecretPermission(ctx, tc, permission)
		e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
			Phase:                tools.DirectIPLifecycleApproved,
			SessionID:            action.Scope.SessionID,
			ToolCallID:           tc.Identity.ToolCallID,
			ActionDigest:         actionDigest,
			AuthorizationSource:  authzledger.AuthorizationSourceHuman,
			DeclaredDestinations: declared,
		})
		return nil
	}
	switch final.Status {
	case api.CheckpointStatusPending:
		// A pending checkpoint has no terminal lifecycle event.
	case api.CheckpointStatusRejected, api.CheckpointStatusApproved:
		e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
			Phase:                tools.DirectIPLifecycleDenied,
			SessionID:            action.Scope.SessionID,
			ToolCallID:           tc.Identity.ToolCallID,
			ActionDigest:         actionDigest,
			AuthorizationSource:  authzledger.AuthorizationSourceHuman,
			DeclaredDestinations: declared,
		})
	case api.CheckpointStatusExpired:
		e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
			Phase:                tools.DirectIPLifecycleDenied,
			SessionID:            action.Scope.SessionID,
			ToolCallID:           tc.Identity.ToolCallID,
			ActionDigest:         actionDigest,
			AuthorizationSource:  authzledger.AuthorizationSourceExpiry,
			DeclaredDestinations: declared,
		})
	case api.CheckpointStatusCanceled:
		source := authzledger.AuthorizationSourceUserStop
		if final.ResolvedBy == authzledger.ResolvedByHostStop {
			source = authzledger.AuthorizationSourceHostStop
		}
		e.emitDirectIPLifecycle(tools.DirectIPLifecycleEvent{
			Phase:                tools.DirectIPLifecycleDenied,
			SessionID:            action.Scope.SessionID,
			ToolCallID:           tc.Identity.ToolCallID,
			ActionDigest:         actionDigest,
			AuthorizationSource:  source,
			DeclaredDestinations: declared,
		})
	}
	return isolationCheckpointReject(policycode.SandboxDirectIpDenied, final)
}

func DirectIPTargetLabel(command string) string {
	if command = strings.TrimSpace(command); command != "" {
		return command
	}
	return "Direct outbound networking"
}

// FinalizeDirectIPForSpawn consumes the current-call direct-IP permit immediately before spawn.

func directIPRequestDigest(declared []string) string {
	cp := append([]string(nil), declared...)
	sort.Strings(cp)
	sum := sha256.Sum256([]byte(strings.Join(cp, "\x00")))
	return hex.EncodeToString(sum[:])
}

func directIPConfinementDigest(c hitl.Contained) string {
	parts := []string{
		hitl.RootsDigest(c.Roots),
		c.Egress,
		directIPNarrowingDigest(c),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x01")))
	return hex.EncodeToString(sum[:])
}

// directIPNarrowingDigest binds transport and port scope.
func directIPNarrowingDigest(c hitl.Contained) string {
	for _, permit := range c.EffectiveBoundaryPermits() {
		if permit.Kind == hitl.BoundaryPermitDirectIP && strings.TrimSpace(permit.Digest) != "" {
			return permit.Digest
		}
	}
	if c.DirectIP {
		return "enabled"
	}
	return ""
}

func directIPCoalesceKey(actionDigest, requestDigest string) (identitykey.Key, error) {
	return identitykey.Of(actionDigest, "direct_ip", requestDigest)
}

func directIPVisibility(requested bool) string {
	if requested {
		return hitl.DirectIPVisibilityUnobserved
	}
	return "none"
}
