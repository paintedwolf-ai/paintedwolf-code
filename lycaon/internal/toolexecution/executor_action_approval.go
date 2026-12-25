package toolexecution

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythoncatalog"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/settings"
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
		Mutations: hitl.ActionMutations{
			AgentPolicy: policyWriteTargets(confReq, tc.ActiveRootPath()),
		},
		Invocation: hitl.ActionInvocation{
			NativeInputs:       tc.Invocation.NativeInputs,
			BoundStages:        toolcontract.CloneExecutionStages(tc.Invocation.NativeStages),
			Tool:               tool,
			EntryTool:          tc.Invocation.EntryTool,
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
	if tool == toolcontract.ToolCommandStop && e.backgroundCommand != nil {
		handle, _ := args["handle"].(string)
		action.Presentation.Command = e.backgroundCommand(tc.Identity.SessionID, handle)
	}
	var coordination *hitl.ApprovalResult
	if toolcontract.IsClass(tool, toolcontract.ClassStartsWorkerRound) {
		var err error
		if coordination, err = e.coordinationAsk(ctx, tc); err != nil {
			return nil, err
		}
	}
	if coordination != nil {
		action.Resources.ReadsWorkerRecords = true
		combined := hitl.ApprovalResult{}
		if approvalResult != nil {
			combined = *approvalResult
		}
		combined.MatchedRules = append(slices.Clone(combined.MatchedRules), coordination.MatchedRules...)
		approvalResult = &combined
	}
	args, err := e.awaitActionApproval(ctx, action, args, tc, approvalResult)
	if err == nil && coordination != nil {
		// This card named the records too, so the call has its answer.
		tcPtr.Host.AskCoordination = func(context.Context, map[string]any) error { return nil }
	}
	return args, err
}

func (e *Approvals) awaitActionApproval(ctx context.Context, action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, approvalResult *hitl.ApprovalResult) (map[string]any, error) {
	tool := action.Invocation.Tool
	approvalMatches := approvalRuleMatches(approvalResult)
	decision := approvalDecision(approvalResult)
	detection := detectionOf(approvalResult)
	explanation := e.explain(action, decision)
	title := approvalTitle(tool, approvalMatches)
	grantDelta := ""
	if approvalResult != nil {
		grantDelta = approvalResult.GrantDelta
	}
	// Reserve a rationale placeholder only when a rationale will be requested.
	rationaleComing := e.aiRationale != nil && e.aiRationale.Enabled()
	review := toolApprovalRaise{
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
	permission, err := e.Secrets.composeToolSecretReview(ctx, &review, tc)
	if err != nil {
		return nil, err
	}
	final, err := e.raiseAndWaitToolApproval(ctx, review)
	if err != nil {
		return nil, err
	}
	if err := e.settleApproval(ctx, action, final); err != nil {
		return nil, err
	}
	approveSecretPermission(tc.Effects.Secrets, permission)
	return args, nil
}

// explain renders the card's copy; the gate that asks adds its reason.
func (e *Approvals) explain(action hitl.ProposedAction, decision *gate.Decision) *hitl.ApprovalExplanation {
	if e.approvalExplainer == nil && decision == nil {
		return nil
	}
	var text toolapproval.ApprovalExplanation
	if e.approvalExplainer != nil {
		text = e.approvalExplainer.ExplainApproval(action)
	}
	text = toolapproval.ExplainGate(text, decision)
	return &hitl.ApprovalExplanation{What: text.What, Who: text.Who, IfWrong: text.IfWrong, AllowLine: text.AllowLine}
}

func approvalTitle(tool string, matches []hitl.ApprovalRuleMatch) string {
	if len(matches) > 0 && matches[0].Command != "" {
		return fmt.Sprintf("Approve command: %s", matches[0].Command)
	}
	return fmt.Sprintf("Approve %s", tool)
}

// settleApproval turns a decided card into nil or the refusal it stands for.
func (e *Approvals) settleApproval(ctx context.Context, action hitl.ProposedAction, final *hitl.CheckpointResponse) error {
	switch {
	case hitl.CheckpointAuthorizes(final):
		recordAuthorizedCheckpoint(ctx, action, final)
		return nil
	case final.Status == hitl.DecisionStatusRejected || final.Status == hitl.DecisionStatusApproved:
		return e.approvalRefusal(policycode.ApprovalDenied)
	case final.Status == hitl.DecisionStatusExpired:
		return e.approvalRefusal(policycode.ApprovalExpired)
	case final.Status == hitl.DecisionStatusCanceled:
		return e.approvalRefusal(policycode.ApprovalCanceled)
	default:
		return fmt.Errorf("approval decision unresolved: %s", final.Status)
	}
}

// ApproveRecordsKinds raises one production approval card covering the exact
// requested record kinds for this invocation, with no grant beyond this call.
func (e *Approvals) ApproveRecordsKinds(
	ctx context.Context,
	tc tools.ToolContext,
	kinds []recordrelations.Kind,
	rels []recordrelations.Name,
) error {
	if e == nil || e.checkpointMgr == nil {
		return fmt.Errorf("records approval review unavailable")
	}
	if len(kinds) == 0 {
		return nil
	}
	kindLabels := make([]string, 0, len(kinds))
	targets := make([]hitl.ApprovalTarget, 0, len(kinds))
	for _, k := range kinds {
		kindLabels = append(kindLabels, string(k))
		targets = append(targets, hitl.ApprovalTarget{Kind: api.ApprovalTargetKindRecords, Label: string(k)})
	}
	relLabels := make([]string, 0, len(rels))
	for _, r := range rels {
		relLabels = append(relLabels, string(r))
	}
	subject := strings.Join(kindLabels, ",")
	tool := strings.TrimSpace(tc.Invocation.EntryTool)
	if tool == "" {
		tool = "sqlite3"
	}
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: tool, EntryTool: tc.Invocation.EntryTool},
		Scope: hitl.ActionScope{
			ProjectID:     tc.Identity.ProjectID,
			SessionID:     tc.Identity.SessionID,
			RootSessionID: tc.ChatSessionID(),
		},
		Resources: hitl.ActionResources{
			ApprovalCategory: string(settings.ApprovalCategoryRecords),
			ApprovalSubject:  subject,
		},
	}
	title := fmt.Sprintf("Allow reading %s host records", strings.Join(kindLabels, ", "))
	option := hitl.ApprovalOption{
		ID:             "approve_records_once",
		Kind:           hitl.ApprovalOptionCurrentAction,
		Rung:           hitl.ApprovalRungOnce,
		Title:          hitl.TitleAllowOnce,
		Coverage:       "only the requested record kinds for this call",
		ExpiresWhen:    hitl.ExpiresAfterThisAction,
		ReaskWhen:      hitl.ReaskWhenActionRunsAgain,
		DecisionAction: "approve",
		Authority:      []hitl.ApprovalAuthorityDelta{{Kind: hitl.AuthorityCurrentAction}},
	}
	plan, err := hitl.NewApprovalPlan(
		action,
		hitl.ApprovalStagePreSpawn,
		hitl.ApprovalSubject{Kind: hitl.ApprovalSubjectAction, Title: title, Targets: targets},
		hitl.ApprovalPresentation{
			Action:  "Read host records",
			Tool:    tool,
			Command: strings.Join(relLabels, ", "),
			Impact:  "Reads host record relations for the approved kinds in this call only",
			Gate:    api.GateUserRule,
			Cited: []hitl.PresentedFact{{
				Gate:   api.GateUserRule,
				Key:    "records_kinds",
				Value:  subject,
				Source: "approval_rules",
			}},
		},
		[]api.ApprovalGate{api.GateUserRule},
		[]hitl.ApprovalOption{option},
		hitl.FaceContext{},
	)
	if err != nil {
		return err
	}
	final, err := e.raiseAndWaitToolApproval(ctx, toolApprovalRaise{
		Action:                 action,
		Plan:                   plan,
		Title:                  title,
		ToolCallID:             tc.Identity.ToolCallID,
		ProjectID:              tc.Identity.ProjectID,
		SkipGrantOfferAutofill: true,
		Presence:               tc.Effects.Presence,
	})
	if err != nil {
		return err
	}
	err = e.settleApproval(ctx, action, final)
	if err != nil && (final.Status == hitl.DecisionStatusRejected || final.Status == hitl.DecisionStatusApproved) {
		return errors.Join(recordrelations.ErrAskDenied, err)
	}
	return err
}
