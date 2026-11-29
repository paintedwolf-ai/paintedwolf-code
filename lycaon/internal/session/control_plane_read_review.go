package session

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func (b *WriteRootCheckpointBroker) authorizeControlPlaneRead(
	ctx context.Context,
	in command.SandboxReadPathAsk,
	binding confine.ControlPlaneAccessBinding,
	review sandboxPathReview,
) (command.SandboxReadPathResult, error) {
	out := command.SandboxReadPathResult{ProposedReadPath: binding.Path}
	tool := strings.TrimSpace(in.ToolName)
	if !settings.IsCommandToolName(tool) {
		out.Denied, out.DenialCause = true, isolation.PathDenialControlPlanePolicy
		return out, nil
	}
	sessionID, chatID := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	identity := confine.ControlPlaneInvocation{
		ProjectID: in.ProjectID, SessionID: sessionID, ToolCallID: in.ToolCallID, ExecutionID: in.ExecutionID,
	}
	action := controlPlaneReadAction(in, binding, identity, chatID)
	if b.Authority != nil {
		evaluated, err := b.Authority.Evaluate(ctx, action)
		if err != nil {
			return out, err
		}
		if evaluated != nil && evaluated.Denied {
			out.Denied, out.DenialCause = true, isolation.PathDenialApprovalRule
			out.DeniedRules = append(out.DeniedRules, evaluated.MatchedRules...)
			b.recordRuleDeny(ctx, sessionID, in.ProjectDir, "read_path", map[string]any{"proposed_read_path": binding.Path}, out.DeniedRules)
			return out, nil
		}
	}
	digest := hitl.GrantKey(action)
	if permit := b.ReadRuntime.ControlPlaneRead(identity, binding, digest); permit != nil {
		out.Authorized, out.ControlPlaneRead = true, permit
		return out, nil
	}
	resolved, err := review(ctx, sandboxAskRequest{
		Gate: b.ReadRuntime, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: sessionID, ProjectID: in.ProjectID, ToolCallID: in.ToolCallID,
		Key: "control-plane-read/" + digest, Tool: "read_path",
		AskFamily: authzledger.AskFamilyReadPath, CheckpointLabel: "control-plane read",
		BuildCard: func() (sandboxAskCard, error) {
			return buildControlPlaneReadCard(in, action, binding, identity, digest)
		},
	})
	if err != nil || !resolved.Answered {
		return out, err
	}
	out.Raised, out.Denied, out.DenialCause = resolved.Raised, resolved.Denied, resolved.DenialCause
	out.ApprovalResolvedBy, out.UserGuidance = resolved.ResolvedBy, resolved.UserGuidance
	if !resolved.Authorized {
		return out, nil
	}
	out.ControlPlaneRead = b.ReadRuntime.ControlPlaneRead(identity, binding, digest)
	if out.ControlPlaneRead == nil {
		return out, &toolrejection.ToolReject{Code: isolation.CodeApprovalUnavailable}
	}
	out.Authorized = true
	return out, nil
}

func controlPlaneReadAction(
	in command.SandboxReadPathAsk,
	binding confine.ControlPlaneAccessBinding,
	identity confine.ControlPlaneInvocation,
	chatID string,
) hitl.ProposedAction {
	effectID := identity.ExecutionID
	if effectID == "" {
		effectID = identity.ToolCallID
	}
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: in.ToolName, Files: []string{binding.Path}, ResolvedFiles: []string{binding.ResolvedPath},
			ToolCallID: in.ToolCallID, ActionID: effectID,
			Args: map[string]any{"command": in.Command, "control_plane_read": binding},
		},
		Scope: hitl.ActionScope{
			ProjectID: in.ProjectID, ProjectDir: in.ProjectDir, SessionID: identity.SessionID, RootSessionID: chatID,
			SessionScratchRoot: in.SessionScratchRoot, SessionOutputRoot: in.SessionOutputRoot,
		},
		Presentation: hitl.ActionPresentation{Command: sandboxAskCommandSummary(in.Command)},
	}
}

func buildControlPlaneReadCard(
	in command.SandboxReadPathAsk,
	action hitl.ProposedAction,
	binding confine.ControlPlaneAccessBinding,
	identity confine.ControlPlaneInvocation,
	digest string,
) (sandboxAskCard, error) {
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerConsent |
			gate.ProducerFilePath | gate.ProducerLease | gate.ProducerRule,
		File: &gate.FileTarget{Path: binding.Path, Mode: gate.ModeRead, OutsideRoots: true, ProtectedSubject: true},
	}, gate.PostureStrict)
	option := hitl.CurrentActionOption()
	option.Authority = []hitl.ApprovalAuthorityDelta{{
		Kind:      hitl.AuthorityControlPlaneReadPermit,
		SessionID: identity.SessionID, ToolCallID: identity.ToolCallID, ExecutionID: identity.ExecutionID,
		ActionDigest:     digest,
		ControlPlaneRead: &hitl.ApprovalControlPlaneRead{ProjectID: identity.ProjectID, Binding: binding},
	}}
	subject := hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectReadPathSet, Title: "Read a protected host file",
		Targets: []hitl.ApprovalTarget{{Kind: "control_plane_read", Label: binding.Path, Details: map[string]any{
			"subject": binding.Subject, "access": binding.Access,
		}}},
	}
	primary, cited, reasons := hitl.PresentDecision(decision)
	plan, err := hitl.NewApprovalPlan(action, hitl.ApprovalStagePreSpawn, subject, hitl.ApprovalPresentation{
		Action: "Protected host-file read", Tool: in.ToolName, Command: action.Presentation.Command,
		Who: "this command", Impact: "Read this exact host file once.",
		IfWrong:   "The command can copy the contents of the file.",
		AllowLine: "reading " + binding.Path, Gate: primary, Cited: cited,
	}, reasons, []hitl.ApprovalOption{option}, hitl.FaceContext{})
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return sandboxAskCard{Action: action, Title: subject.Title, Plan: plan, Decision: decision}, nil
}
