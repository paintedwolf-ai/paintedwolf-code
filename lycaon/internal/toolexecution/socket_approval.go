package toolexecution

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *Capabilities) awaitSocketCapabilities(
	ctx context.Context,
	action hitl.ProposedAction,
	actionDigest string,
	grants []confine.SocketGrant,
	chatByPair map[string]struct{},
	tc tools.ToolContext,
	approval *hitl.ApprovalResult,
	direct *directIPApprovalReview,
) error {
	if len(grants) == 0 {
		return nil
	}
	title := "Allow local services"
	if len(grants) == 1 {
		title = "Allow local service: " + filepath.Base(grants[0].ApprovedPath)
	}
	explanation := &hitl.ApprovalExplanation{
		What:      fmt.Sprintf(hitl.SocketWhatFormat, len(grants)),
		Who:       hitl.WhoAgentCommand,
		IfWrong:   hitl.SocketIfWrong,
		AllowLine: hitl.SocketAllowLine,
	}
	replaced := ""
	if e.socketRuntime != nil {
		if paths := e.socketRuntime.ReplacedSockets(action.ChatSession(), grants); len(paths) > 0 {
			replaced = " " + fmt.Sprintf(hitl.SocketReplacedFormat, strings.Join(paths, ", "))
		}
	}
	if tc.Invocation.Contract.SocketArg != "" {
		explanation.Who, explanation.IfWrong = hitl.WhoAgentAction, hitl.SocketDialIfWrong
	}
	targets := make([]hitl.SocketCapabilityTarget, 0, len(grants))
	approvalTargets := make([]hitl.ApprovalTarget, 0, len(grants))
	authorityTargets := make([]hitl.ApprovalSocketTarget, 0, len(grants))
	for _, grant := range grants {
		_, alreadyChat := chatByPair[capabilitygrants.SocketGrantPairKey(grant)]
		targets = append(targets, hitl.SocketCapabilityTarget{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding, AlreadyChatGranted: alreadyChat})
		approvalTargets = append(approvalTargets, hitl.ApprovalTarget{Kind: api.ApprovalTargetKindSocket, Label: grant.ApprovedPath, Details: map[string]any{"approved_path": grant.ApprovedPath, "resolved_path": grant.ResolvedPath}})
		authorityTargets = append(authorityTargets, hitl.ApprovalSocketTarget{ApprovedPath: grant.ApprovedPath, ResolvedPath: grant.ResolvedPath, Binding: grant.Binding})
	}
	socketPayload := &hitl.SocketCapability{
		Targets:            targets,
		EffectiveAuthority: hitl.SocketAuthorityOutsideSandboxDaemon,
	}
	axisOffers := []hitl.ApprovalGrantOffer(nil)
	if approval != nil && approval.Decision != nil && approval.Decision.Reuse().Offered() {
		axisOffers = capabilitygrants.SocketExecutionGrantOffers(action, grants)
	}
	absorbed, err := e.Approvals.absorbedGrantOffers(action, approval)
	if err != nil {
		return err
	}
	grantOffers := append(append([]hitl.ApprovalGrantOffer(nil), axisOffers...), absorbed...)
	permit := socketPermitDelta(action, actionDigest, tc, authorityTargets)
	options := socketCapabilityOptions(permit, axisOffers, absorbed)
	options = attachRealizationWriteRoots(options, action, tc.Host.RealizationWriteRoots)
	planAction := action
	subjectKind := hitl.ApprovalSubjectSocketSet
	presentationAction := "Connect to local services"
	coalesceKey := capabilitygrants.SocketSetCoalesceKey(action, grants).String()
	if direct != nil {
		planAction = direct.Action
		title = "Allow command capabilities"
		subjectKind = hitl.ApprovalSubjectActionSet
		presentationAction = "Use local services and direct network access"
		approvalTargets = append(approvalTargets, hitl.ApprovalTarget{
			Kind: api.ApprovalTargetKindDirectIP, Label: DirectIPTargetLabel(direct.Action.Presentation.Command),
			Details: map[string]any{"declared_destinations": direct.Lease.DeclaredDestinations, "visibility": hitl.DirectIPVisibilityUnobserved},
		})
		for i := range options {
			options[i].Authority = append(options[i].Authority, combinedDirectIPAuthority(options[i], *direct, tc)...)
			options[i].Coverage += "; direct network access for the same action"
		}
		coalesceKey += ":direct_ip:" + direct.Lease.ActionDigest
		explanation.What = fmt.Sprintf("Connect to %d local service target(s) and use direct network access whose destinations the app cannot observe.", len(grants))
		explanation.IfWrong = "The local services and unobserved network destinations can cause effects outside the filesystem sandbox."
		explanation.AllowLine = "the listed local services and direct network access for this action"
	}
	explanation.What += replaced
	primaryGate, cited, reasons := hitl.PresentDecision(approvalDecision(approval))
	options = append(options, e.Approvals.quietOptionsFor(planAction, approvalDecision(approval))...)
	plan, err := hitl.NewApprovalPlan(planAction, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: subjectKind, Title: title, Targets: approvalTargets,
	}, hitl.ApprovalPresentation{
		Action: presentationAction, Tool: planAction.Invocation.Tool, Command: planAction.Presentation.Command,
		Impact: explanation.What, Who: explanation.Who, IfWrong: explanation.IfWrong, AllowLine: explanation.AllowLine,
		Gate: primaryGate, Cited: cited, GrantDelta: approvalGrantDelta(approval),
		Detection: detectionOf(approval),
	}, reasons, options, hitl.FaceContext{})
	if err != nil {
		return toolrejection.ApprovalPlanInvalid()
	}
	permissionContext := tc
	permissionContext.Socket.SocketGrants = append([]confine.SocketGrant(nil), grants...)
	permission, err := e.Secrets.prepareSecretPermission(ctx, action.Invocation.Tool, action.Invocation.Args, permissionContext)
	if err != nil {
		return err
	}
	plan, err = hitl.ComposeSecretPermission(plan, planAction, permission, hitl.FaceContext{})
	if err != nil {
		return toolrejection.ApprovalPlanInvalid()
	}
	coalesceKey = permission.Key(coalesceKey)
	final, err := e.Approvals.raiseAndWaitToolApproval(ctx, toolApprovalRaise{
		Action:                 planAction,
		Plan:                   plan,
		SecretScreenHit:        permission != nil,
		Title:                  title,
		ToolCallID:             tc.Identity.ToolCallID,
		ProjectID:              tc.Identity.ProjectID,
		Explanation:            explanation,
		GrantOffers:            grantOffers,
		CoalesceKey:            coalesceKey,
		Payload:                socketPayload,
		SkipGrantOfferAutofill: true,
		ApprovalMatches:        approvalRuleMatches(approval),
		Decision:               approvalDecision(approval),
		Detection:              detectionOf(approval),
		GrantDelta:             approvalGrantDelta(approval),
	})
	if err != nil {
		return err
	}
	if !hitl.CheckpointAuthorizes(final) {
		return isolationCheckpointReject(policycode.SandboxSocketPathDenied, final)
	}
	// An approval with no card (a live quiet) chose no option, so nothing
	// installed the once-permits the answer grants.
	if final.CheckpointID == "" {
		e.issueQuietSocketPermits(tc, actionDigest, grants, direct)
	}
	approveCapabilitySecretPermission(ctx, tc, permission)
	return nil
}

// issueQuietSocketPermits installs the once-permits a card's answer grants
// when a live quiet answered it without a card.
func (e *Capabilities) issueQuietSocketPermits(tc tools.ToolContext, actionDigest string, grants []confine.SocketGrant, direct *directIPApprovalReview) {
	if e.socketRuntime != nil {
		for _, grant := range grants {
			e.socketRuntime.IssuePermit(tc.ChatSessionID(), tc.PermitIdentity(), actionDigest, grant)
		}
	}
	if direct != nil && e.directIPRuntime != nil {
		e.directIPRuntime.IssuePermit(tc.PermitIdentity(), direct.Lease.ActionDigest, direct.Lease.RequestDigest, direct.Lease.ConfinementDigest)
	}
}
