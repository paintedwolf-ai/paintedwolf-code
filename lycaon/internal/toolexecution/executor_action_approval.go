package toolexecution

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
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
	if names, err := toolcontract.OperationNames(tool); err == nil && e.stoppedJobs != nil && slices.Contains(names, toolcontract.ToolProcessSignal) {
		action.Presentation.Jobs = e.stoppedJobs(tc.Identity.SessionID, stopWords(action.Invocation))
	}
	return e.awaitActionApproval(ctx, action, args, tc, approvalResult)
}

// stopWords are a stop command's words: its bound stages once it is reached, and
// its reviewed operands before the program runs.
func stopWords(call hitl.ActionInvocation) []string {
	var words []string
	for _, stage := range call.BoundStages {
		words = append(words, stage.Argv...)
	}
	if len(words) > 0 {
		return words
	}
	operands, _ := call.Args["operands"].([]any)
	for _, operand := range operands {
		if word, ok := operand.(string); ok {
			words = append(words, word)
		}
	}
	return words
}

func (e *Approvals) awaitActionApproval(ctx context.Context, action hitl.ProposedAction, args map[string]any, tc tools.ToolContext, approvalResult *hitl.ApprovalResult) (map[string]any, error) {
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
	switch {
	case hitl.CheckpointAuthorizes(final):
		approveSecretPermission(tc.Effects.Secrets, permission)
		recordAuthorizedCheckpoint(ctx, action, final)
		return args, nil
	case final.Status == hitl.DecisionStatusRejected || final.Status == hitl.DecisionStatusApproved:
		return nil, e.approvalRefusal(policycode.ApprovalDenied)
	case final.Status == hitl.DecisionStatusExpired:
		return nil, e.approvalRefusal(policycode.ApprovalExpired)
	case final.Status == hitl.DecisionStatusCanceled:
		return nil, e.approvalRefusal(policycode.ApprovalCanceled)
	default:
		return nil, fmt.Errorf("approval decision unresolved: %s", final.Status)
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
	if hitl.CheckpointAuthorizes(final) {
		recordAuthorizedCheckpoint(ctx, action, final)
		return nil
	}
	return e.approvalRefusal(policycode.ApprovalDenied)
}
