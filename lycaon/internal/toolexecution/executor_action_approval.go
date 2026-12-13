package toolexecution

import (
	"context"
	"fmt"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"strings"

	"github.com/lycaon/lycaon/internal/approvaloutcome"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
			Args:               args,
			Files:              append(filesFromArgs(tool, args), policyWritePaths(confReq)...),
			ResolvedFiles:      append(ResolvedApprovalFiles(tool, args, tc), policyWritePaths(confReq)...),
			NativePathTargets:  nativePathTargetsFromArgs(tool, args),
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
			SocketScopes:            append([]string(nil), tc.Socket.SocketScopes...),
			SocketGrantStates:       append([]string(nil), tc.Socket.SocketGrantStates...),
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
	} else if tool == "command" || tool == "verify" || tool == "terminal_open" {
		action.Presentation.Command = commandsurface.PrimaryCommandLine(args, nil)
	} else if tool == "python" {
		rawCwd, _ := args["cwd"].(string)
		script, _ := args["script"].(string)
		layout := projectpaths.BuildPythonLayout(tc, tc.Source.ReadOnly || tc.Source.AskMode)
		var boundInv projectpaths.PythonBoundInvocation
		if boundCwd, cwdErr := projectpaths.BindPythonCWD(ctx, tc, layout, rawCwd); cwdErr == nil {
			boundInv.CWD = boundCwd
			boundInv.HasCWD = true
			if script != "" {
				if boundScript, scriptErr := projectpaths.BindPythonScript(ctx, tc, layout, boundCwd, script); scriptErr == nil && boundScript.GuestPath != "" {
					boundInv.Script = boundScript
					boundInv.HasScript = true
					action.Presentation.Command = boundScript.GuestPath
				} else {
					action.Presentation.Command = script
				}
			}
			tcPtr.Host.BoundPython = &boundInv
		} else if script != "" {
			if abs, err := tools.ApprovalFolderVariablePath(tc, script); err == nil && abs != "" {
				action.Presentation.Command = abs
			} else {
				action.Presentation.Command = script
			}
		} else if mod, _ := args["module"].(string); strings.TrimSpace(mod) != "" {
			action.Presentation.Command = "-m " + mod
		}
		if action.Presentation.Command == "" {
			if mod, _ := args["module"].(string); strings.TrimSpace(mod) != "" {
				action.Presentation.Command = "-m " + mod
			}
		}
	}
	if tool == "command_stop" && e.backgroundCommand != nil {
		handle, _ := args["handle"].(string)
		action.Presentation.Command = e.backgroundCommand(tc.Identity.SessionID, handle)
	}
	return e.awaitActionApproval(ctx, action, args, tc, approvalResult)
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
		return nil, e.approvalRefusal(approvaloutcome.CodeApprovalDenied)
	case final.Status == hitl.DecisionStatusExpired:
		return nil, e.approvalRefusal(approvaloutcome.CodeApprovalExpired)
	case final.Status == hitl.DecisionStatusCanceled:
		return nil, e.approvalRefusal(approvaloutcome.CodeApprovalCanceled)
	default:
		return nil, fmt.Errorf("approval decision unresolved: %s", final.Status)
	}
}
