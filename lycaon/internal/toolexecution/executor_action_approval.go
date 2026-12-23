package toolexecution

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
		Mutations: hitl.ActionMutations{
			AgentPolicy: policyWriteTargets(confReq, tc.ActiveRootPath()),
		},
		Invocation: hitl.ActionInvocation{
			NativeInputs:       tc.Invocation.NativeInputs,
			BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
			Tool:               tool,
			EntryTool:          tc.Invocation.EntryTool,
			CatalogOperation:   hitl.CatalogOperationFor(tc.Invocation.NativeOperation),
			Args:               args,
			Files:              append(filesFromArgs(tool, args, tc.Invocation.PathArguments, tc.Invocation.NativeOperation), policyWritePaths(confReq)...),
			ResolvedFiles:      append(ResolvedApprovalFiles(tool, args, tc), policyWritePaths(confReq)...),
			NativePathTargets:  nativePathTargetsFromArgs(tool, args, tc.Invocation.NativeOperation),
			ApprovedFileAccess: append([]pathgrant.Path(nil), tc.Files.ApprovedFileAccess...),
			ActionID:           tc.EffectActionID(),
		},
		Resources: hitl.ActionResources{
			HostResources:        append([]string(nil), tc.Host.HostResources...),
			HostResourceFamilies: append([]string(nil), tc.Host.HostResourceFamilies...),
		},
		Scope: hitl.ActionScope{
			ProjectID:          tc.Identity.ProjectID,
			ProjectDir:         tc.ActiveRootPath(),
			SessionID:          tc.Identity.SessionID,
			RootSessionID:      tc.ChatSessionID(),
			SessionScratchRoot: tc.Host.SessionScratchDir,
			SessionOutputRoot:  tc.Host.SessionOutputDir,
			GrantedWriteRoots:  append([]string(nil), confReq.GrantedWriteRoots...),
		},
		Sockets: hitl.ActionSockets{
			SocketGrants:            append([]confine.SocketGrant(nil), tc.Socket.SocketGrants...),
			SocketScopes:            maps.Clone(tc.Socket.SocketScopes),
			AuthorizedSocketDigests: append([]string(nil), tc.Socket.AuthorizedSocketDigests...),
		},
		Egress: hitl.ActionEgress{
			AuthorizedDirectIP:   tc.Direct.DirectIPAuthorized,
			DirectIPRequested:    tc.Direct.DirectIPRequested,
			Visibility:           directIPVisibility(tc.Direct.DirectIPRequested),
			DeclaredDestinations: append([]string(nil), tc.Direct.DirectIPDeclared...),
		},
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
	if meta, ok := e.Metadata.registry.Meta(action.Invocation.RegistryTool()); ok {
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
	if tool == toolcontract.ToolCommandStop && e.backgroundCommand != nil {
		handle, _ := args["handle"].(string)
		action.Presentation.Command = e.backgroundCommand(tc.Identity.SessionID, handle)
	}
	return e.awaitActionApproval(ctx, action, args, tc, approvalResult)
}

func (e *Approvals) awaitActionApproval(ctx context.Context, action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, approvalResult *hitl.ApprovalResult) (map[string]any, error) {
	final, err := e.answerActionReview(ctx, e.actionReview(action, args, tc, approvalResult), tc)
	if err != nil {
		return nil, err
	}
	switch {
	case hitl.CheckpointAuthorizes(final):
		return args, nil
	case final.Status == hitl.DecisionStatusRejected || final.Status == hitl.DecisionStatusApproved:
		return nil, e.approvalRefusal(policycode.ApprovalDenied)
	default:
		return nil, e.unansweredReview(final)
	}
}

// awaitContentReview asks about a change a review rule covers and no approval
// rule asks about. The answer covers these bytes only.
func (e *Approvals) awaitContentReview(ctx context.Context, action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, path string) error {
	_, decision := gate.Evaluate(gate.Facts{Stage: gate.StagePreSpawn, Ran: gate.ProducerApprovalRequest,
		ApprovalRequest: &gate.ApprovalRequest{Count: 1}}, gate.PostureLight)
	review := e.actionReview(action, args, tc, &hitl.ApprovalResult{Decision: decision})
	review.Title = "Review edit: " + path
	review.Explanation = &hitl.ApprovalExplanation{What: "Change " + path + ".", AllowLine: "this change"}
	review.GrantOffers, review.SkipGrantOfferAutofill = nil, true
	final, err := e.answerActionReview(ctx, review, tc)
	if err != nil {
		return err
	}
	switch {
	case hitl.CheckpointAuthorizes(final):
		return nil
	case final.Status == hitl.DecisionStatusRejected || final.Status == hitl.DecisionStatusApproved:
		reject := &toolrejection.ToolReject{Code: policycode.ContentApplyRejected, Data: map[string]any{"path": path}}
		if final.Result != nil {
			toolrejection.AttachUserGuidance(reject, strings.TrimSpace(final.Result.Comments))
		}
		return reject
	default:
		return e.unansweredReview(final)
	}
}

func (e *Approvals) unansweredReview(final *hitl.CheckpointResponse) error {
	switch final.Status {
	case hitl.DecisionStatusExpired:
		return e.approvalRefusal(policycode.ApprovalExpired)
	case hitl.DecisionStatusCanceled:
		return e.approvalRefusal(policycode.ApprovalCanceled)
	default:
		return fmt.Errorf("approval decision unresolved: %s", final.Status)
	}
}

func (e *Approvals) actionReview(action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, approvalResult *hitl.ApprovalResult) toolApprovalRaise {
	tool := action.Invocation.Tool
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
		}
	}
	title := fmt.Sprintf("Approve %s", tool)
	if len(approvalMatches) > 0 && approvalMatches[0].Command != "" {
		title = fmt.Sprintf("Approve command: %s", approvalMatches[0].Command)
	}
	grantDelta := ""
	if approvalResult != nil {
		grantDelta = approvalResult.GrantDelta
	}
	// Reserve a rationale placeholder only when a rationale will be requested.
	rationaleComing := e.aiRationale != nil && e.aiRationale.Enabled()
	return toolApprovalRaise{
		Action:             action,
		Title:              title,
		ToolCallID:         tc.Identity.ToolCallID,
		ProjectID:          tc.Identity.ProjectID,
		ApprovalMatches:    approvalMatches,
		Explanation:        explanation,
		Decision:           decision,
		Detection:          detection,
		AIRationalePending: rationaleComing,
		AttachRationale:    rationaleComing,
		Rationale:          toolapproval.AIRationaleAttachRequest{ToolContext: tc, Tool: tool, Args: args},
		GrantOffers:        e.grantOffers(action, approvalResult),
		GrantDelta:         grantDelta,
		Presence:           tc.Effects.Presence,
	}
}

func (e *Approvals) answerActionReview(ctx context.Context, review toolApprovalRaise, tc tools.ToolContext) (*hitl.CheckpointResponse, error) {
	permission, err := e.Secrets.composeToolSecretReview(ctx, &review, tc)
	if err != nil {
		return nil, err
	}
	final, err := e.raiseAndWaitToolApproval(ctx, review)
	if err != nil {
		return nil, err
	}
	if hitl.CheckpointAuthorizes(final) {
		approveSecretPermission(tc.Effects.Secrets, permission)
		recordAuthorizedCheckpoint(ctx, review.Action, final)
	}
	return final, nil
}
