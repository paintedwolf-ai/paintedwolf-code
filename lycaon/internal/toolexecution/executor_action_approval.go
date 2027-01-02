package toolexecution

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func (e *Approvals) awaitApproval(
	ctx context.Context,
	tool string,
	args map[string]any,
	tcPtr *tools.ToolContext,
	approvalResult *hitl.ApprovalResult,
	confReq confine.Request,
) (map[string]any, error) {
	tc := *tcPtr
	action := hitl.ProposedAction{
		Mutations: callMutations(confReq, tc.Invocation.Row, tc.ActiveRootPath()),
		Invocation: hitl.ActionInvocation{
			Row:                tc.Invocation.Row,
			NativeInputs:       tc.Invocation.NativeInputs,
			BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
			Tool:               tool,
			ActionEntry:        tc.Invocation.ActionEntry,
			Args:               args,
			Files:              append(invocationFiles(tool, args, tc.Invocation), policyWritePaths(confReq)...),
			EntryFiles:         append(EntryApprovalFiles(tool, args, tc), policyWritePaths(confReq)...),
			ResolvedFiles:      append(ResolvedApprovalFiles(tool, args, tc), policyWritePaths(confReq)...),
			NativePathTargets:  invocationTargets(tool, args, tc.Invocation),
			ApprovedFileAccess: append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
			ActionID:           tc.EffectActionID(),
			OnlyReads:          onlyReads(tc.Invocation.NativeOperation),
		},
		Resources: hitl.ActionResources{
			HostResources:        append([]string(nil), tc.Host.HostResources...),
			HostResourceFamilies: append([]string(nil), tc.Host.HostResourceFamilies...),
		},
		Scope:   tc.ApprovalScope(confReq.GrantedWriteRoots...),
		Sockets: callSockets(tc),
		Egress:  callEgress(tc),
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForRequest(confReq),
			ExecutionBoundaryDigest: executionBoundaryDigestForPolicy(
				normalizedPolicyConfineRequestFromParts(
					confReq,
					tc.ActiveRootPath(),
					tc.Direct.DirectIPRequested,
					tc.Direct.DirectIPAuthorized,
				),
			),
			PackageExecution: tc.Files.PackageExecution,
		},
	}
	if meta, ok := e.Metadata.registry.Meta(tool); ok {
		action.Resources.ApprovalCategory = meta.ApprovalCategory
		action.Resources.ApprovalSubject = meta.ApprovalSubject
	}
	if action.Invocation.BoundStages != nil {
		action.Presentation.Command = strings.Join(action.Invocation.BoundCommands(), " | ")
	} else if toolcontract.IsClass(tool, toolcontract.ClassCommandSurface) {
		action.Presentation.Command = commandsurface.PrimaryCommandLine(args, nil)
	} else if toolcontract.IsClass(tool, toolcontract.ClassPythonExecution) {
		validated, err := projectpaths.ValidatePythonToolArgs(args)
		if err != nil {
			return nil, err
		}
		boundInv, err := projectpaths.BindPythonApproval(ctx, tc, validated)
		if err != nil {
			return nil, err
		}
		switch {
		case boundInv.HasScript:
			action.Presentation.Command = boundInv.Script.GuestPath
		case validated.Mode == pythoncatalog.ModeModule:
			action.Presentation.Command = "-m " + validated.Module
		}
		tcPtr.Host.BoundPython = &boundInv
	}
	if op := tc.Invocation.NativeOperation; op != nil {
		action.Invocation.NativeCommand = op.Command()
		action.Presentation.Jobs, _ = commandprogram.StopTargetLines(args)
	}
	if capture, ok := ctx.Value(preInvokeToolPolicyCaptureKey{}).(*toolPolicyCapture); ok {
		action.Presentation.Command = capture.command
	}
	if approvalResult != nil {
		action.Presentation.FurtherStages = approvalResult.FurtherStages
	}
	if _, err := e.awaitActionApproval(ctx, action, args, tc, approvalResult); err != nil {
		return nil, err
	}
	return args, nil
}

// callSockets lists a call's sockets and those already approved for it. Every
// review of the call reads them here, so an answered socket is not asked again.
func callSockets(tc tools.ToolContext) hitl.ActionSockets {
	return hitl.ActionSockets{
		SocketGrants:            append([]confine.SocketGrant(nil), tc.Socket.SocketGrants...),
		SocketScopes:            maps.Clone(tc.Socket.SocketScopes),
		AuthorizedSocketDigests: append([]string(nil), tc.Socket.AuthorizedSocketDigests...),
	}
}

// callEgress is a call's direct network request and its approval.
func callEgress(tc tools.ToolContext) hitl.ActionEgress {
	return hitl.ActionEgress{
		AuthorizedDirectIP:   tc.Direct.DirectIPAuthorized,
		DirectIPRequested:    tc.Direct.DirectIPRequested,
		Visibility:           directIPVisibility(tc.Direct.DirectIPRequested),
		DeclaredDestinations: append([]string(nil), tc.Direct.DirectIPDeclared...),
	}
}

func (e *Approvals) awaitActionApproval(ctx context.Context, action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, approvalResult *hitl.ApprovalResult) (*hitl.CheckpointResponse, error) {
	final, err := e.answerForAction(ctx, action, args, tc, approvalResult)
	if err != nil {
		return nil, err
	}
	if !hitl.CheckpointAuthorizes(final) {
		return nil, e.declineErr(final)
	}
	return final, nil
}

// answerForAction asks about one action and returns how the request ended.
func (e *Approvals) answerForAction(ctx context.Context, action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, approvalResult *hitl.ApprovalResult) (*hitl.CheckpointResponse, error) {
	tool := action.Invocation.Tool
	if err := e.refuseProjectChange(ctx, tool, args, tc, action.Invocation.NativeCommand, action.FileTargets()); err != nil {
		return nil, err
	}
	approvalMatches := approvalRuleMatches(approvalResult)
	decision := approvalDecision(approvalResult)
	detection := detectionOf(approvalResult)
	var explanation *hitl.ApprovalExplanation
	var copy toolapproval.ApprovalExplanation
	if e.approvalExplainer != nil {
		copy = e.approvalExplainer.ExplainApproval(action)
	}
	// toolapproval.ExplainGate supplies per-gate copy checked by the coverage contract.
	if decision != nil {
		copy = toolapproval.ExplainGate(copy, decision)
	}
	if e.approvalExplainer != nil || decision != nil {
		explanation = &hitl.ApprovalExplanation{
			What:      copy.What,
			Who:       copy.Who,
			IfWrong:   copy.IfWrong,
			AllowLine: copy.AllowLine,

			ProgramRead: copy.ProgramRead,
		}
	}
	title := fmt.Sprintf("Approve %s", tool)
	presented := tool
	if row := action.Invocation.Row; row != nil {
		title, presented = row.Title, row.Title
	}
	if len(approvalMatches) > 0 && approvalMatches[0].Command != "" {
		title = fmt.Sprintf("Approve command: %s", approvalMatches[0].Command)
	}
	grantDelta := ""
	if approvalResult != nil {
		grantDelta = approvalResult.GrantDelta
	}
	// Reserve a rationale placeholder only when a rationale will be requested.
	rationaleComing := e.aiRationale != nil && e.aiRationale.Enabled()
	offers, err := e.grantOffers(action, approvalResult)
	if err != nil {
		return nil, err
	}
	review := toolApprovalRaise{
		Action:                 action,
		Title:                  title,
		ToolCallID:             tc.Identity.ToolCallID,
		ProjectID:              tc.Identity.ProjectID,
		ApprovalMatches:        approvalMatches,
		Explanation:            explanation,
		Decision:               decision,
		Detection:              detection,
		AIRationalePending:     rationaleComing,
		AttachRationale:        rationaleComing,
		Rationale:              toolapproval.AIRationaleAttachRequest{ToolContext: tc, Tool: presented, Args: args},
		GrantOffers:            offers,
		SkipGrantOfferAutofill: true,
		GrantDelta:             grantDelta,
		Presence:               tc.Effects.Presence,
	}
	permission, err := e.Secrets.composeToolSecretReview(ctx, &review, tc)
	if err != nil {
		return nil, err
	}
	if permission != nil && approvalResult != nil {
		approvalResult.FurtherStages = ""
	}
	var opens []hitl.ProgramRead
	if review.Plan == nil && explanation != nil && explanation.ProgramRead != nil {
		opens = hitl.ProgramReads(action, decision)
	}
	final, err := e.raiseAndWaitToolApproval(ctx, review)
	if err != nil {
		return nil, err
	}
	if hitl.CheckpointAuthorizes(final) {
		approveSecretPermission(tc.Effects.Secrets, permission)
		recordAuthorizedCheckpoint(ctx, action, final)
		// A lasting answer installed a grant instead, which can be revoked
		// while the program runs.
		if len(final.Result.GrantIDs) == 0 {
			tc.Files.ProgramReads.Open(opens)
		}
	}
	return final, nil
}

// declineErr classifies unanswered and rejected reviews for tools and record writes.
func (e *Approvals) declineErr(final *hitl.CheckpointResponse) error {
	if final == nil {
		return e.approvalRefusal(policycode.ApprovalDenied)
	}
	switch {
	case final.Status == api.CheckpointStatusRejected || final.Status == api.CheckpointStatusApproved:
		return e.approvalRefusal(policycode.ApprovalDenied)
	case final.Status == api.CheckpointStatusExpired:
		return e.approvalRefusal(policycode.ApprovalExpired)
	case final.Status == api.CheckpointStatusCanceled:
		return e.approvalRefusal(policycode.ApprovalCanceled)
	default:
		return fmt.Errorf("approval decision unresolved: %s", final.Status)
	}
}
