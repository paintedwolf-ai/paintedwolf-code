package session

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

type controlPlaneReviewInput struct {
	identity                  confine.ControlPlaneInvocation
	chatID                    string
	projectDir, tool, command string
	scope                     confine.ControlPlaneAccessScope
	// folders are the call's folders, each of which may have rules of its own.
	folders []pathrule.Folder
}

type controlPlaneReviewResult struct {
	sandboxAskResolution
	permit      *confine.ControlPlanePermit
	deniedRules []hitl.ApprovalRuleMatch
}

func (b *WriteRootCheckpointBroker) authorizeControlPlaneRead(
	ctx context.Context,
	in command.SandboxReadPathAsk,
	binding confine.ControlPlaneAccessBinding,
	review sandboxPathReview,
) (command.SandboxReadPathResult, error) {
	sessionID, chatID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return command.SandboxReadPathResult{}, err
	}
	result, err := b.reviewControlPlane(ctx, b.ReadRuntime, controlPlaneReviewInput{
		identity: confine.ControlPlaneInvocation{
			ProjectID: in.ProjectID, SessionID: sessionID, ToolCallID: in.ToolCallID, ExecutionID: in.ExecutionID, NativeRead: in.NativeRead,
		},
		chatID: chatID, projectDir: in.ProjectDir, tool: in.ToolName, command: in.Command, scope: in.ControlPlaneScope, folders: in.Folders,
	}, binding, review)
	return command.SandboxReadPathResult{
		Raised: result.Raised, Authorized: result.Authorized, Denied: result.Denied, DenialCause: result.DenialCause,
		ApprovalResolvedBy: result.ResolvedBy, UserGuidance: result.UserGuidance, DeniedRules: result.deniedRules,
		ProposedReadPath: binding.Path, ControlPlanePermit: result.permit,
	}, err
}

func (b *WriteRootCheckpointBroker) authorizeControlPlaneWrite(
	ctx context.Context,
	in command.SandboxWriteRootAsk,
	binding confine.ControlPlaneAccessBinding,
	review sandboxPathReview,
) (command.SandboxWriteRootResult, error) {
	sessionID, chatID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return command.SandboxWriteRootResult{}, err
	}
	result, err := b.reviewControlPlane(ctx, b.Runtime, controlPlaneReviewInput{
		identity: confine.ControlPlaneInvocation{
			ProjectID: in.ProjectID, SessionID: sessionID, ToolCallID: in.ToolCallID, ExecutionID: in.ExecutionID,
		},
		chatID: chatID, projectDir: in.ProjectDir, tool: in.ToolName, command: in.Command, scope: in.ControlPlaneScope, folders: in.Folders,
	}, binding, review)
	return command.SandboxWriteRootResult{
		Raised: result.Raised, Authorized: result.Authorized, Denied: result.Denied, DenialCause: result.DenialCause,
		ApprovalResolvedBy: result.ResolvedBy, UserGuidance: result.UserGuidance, DeniedRules: result.deniedRules,
		ProposedWriteRoot: binding.Path, ControlPlanePermit: result.permit,
	}, err
}

func (b *WriteRootCheckpointBroker) reviewControlPlane(
	ctx context.Context,
	runtime *approvalstate.SandboxPathGrantRuntime,
	in controlPlaneReviewInput,
	binding confine.ControlPlaneAccessBinding,
	review sandboxPathReview,
) (controlPlaneReviewResult, error) {
	var out controlPlaneReviewResult
	if !settings.IsCommandToolName(in.tool) && !in.identity.NativeRead {
		out.Denied, out.DenialCause = true, isolation.PathDenialControlPlanePolicy
		return out, nil
	}
	action := controlPlaneAction(in, binding)
	capability, askFamily := "read_path", authzledger.AskFamilyReadPath
	if binding.Access == confine.AccessWrite {
		capability, askFamily = "write_root", authzledger.AskFamilyWriteRoot
	}
	ruleCtx := ctx
	if in.identity.NativeRead {
		ruleCtx = settings.WithExactControlPlaneReads(ctx, []string{binding.Path})
	}
	rules, denied, err := b.controlPlaneDenyRules(ruleCtx, binding, action)
	if err != nil {
		return out, err
	}
	if denied {
		out.Denied, out.DenialCause, out.deniedRules = true, isolation.PathDenialApprovalRule, rules
		b.recordRuleDeny(ctx, in.identity.SessionID, in.projectDir, capability, action.Invocation.Args, rules)
		return out, nil
	}
	digest := hitl.GrantKey(action).String()
	if permit := runtime.ControlPlaneAccess(in.identity, binding, digest); permit != nil {
		out.Authorized, out.permit = true, permit
		return out, nil
	}
	key, err := approvalstate.ControlPlaneAskKey(digest)
	if err != nil {
		return out, err
	}
	answer, err := review(ctx, sandboxAskRequest{
		Gate: runtime, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: in.identity.SessionID, ProjectID: in.identity.ProjectID, ToolCallID: in.identity.ToolCallID,
		Key: key, Tool: capability,
		AskFamily: askFamily, CheckpointLabel: "control-plane access",
		AlreadyAuthorized: func() bool {
			return runtime.ControlPlaneAccess(in.identity, binding, digest) != nil
		},
		BuildCard: func() (sandboxAskCard, error) {
			return buildControlPlaneCard(in, action, binding, digest)
		},
	})
	out.sandboxAskResolution = answer
	if err != nil || !answer.Authorized {
		return out, err
	}
	permit := runtime.ControlPlaneAccess(in.identity, binding, digest)
	if permit == nil {
		out.Authorized = false
		return out, &toolrejection.ToolReject{Code: policycode.SandboxApprovalUnavailable}
	}
	out.permit = permit
	return out, nil
}

func (b *WriteRootCheckpointBroker) controlPlaneDenyRules(
	ctx context.Context, binding confine.ControlPlaneAccessBinding, action hitl.ProposedAction,
) ([]hitl.ApprovalRuleMatch, bool, error) {
	if binding.Access == confine.AccessWrite {
		_, denying, err := b.judgePathRules(ctx, action.Scope, binding.Path)
		if err != nil || len(denying) > 0 {
			return denying, len(denying) > 0, err
		}
	}
	if b.Authority == nil {
		return nil, false, nil
	}
	evaluated, err := b.Authority.Evaluate(ctx, action)
	if err != nil {
		return nil, false, err
	}
	if evaluated != nil && evaluated.Denied {
		return evaluated.MatchedRules, true, nil
	}
	return nil, false, nil
}

func controlPlaneAction(in controlPlaneReviewInput, binding confine.ControlPlaneAccessBinding) hitl.ProposedAction {
	effectID := in.identity.ExecutionID
	if effectID == "" {
		effectID = in.identity.ToolCallID
	}
	return hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: strings.TrimSpace(in.tool), Files: []string{binding.Path}, ResolvedFiles: []string{binding.ResolvedPath},
			ToolCallID: in.identity.ToolCallID, ActionID: effectID,
			Args: map[string]any{"command": in.command, "control_plane_access": binding},
		},
		Scope: hitl.ActionScope{
			ProjectID: in.identity.ProjectID, ProjectDir: in.projectDir, Folders: in.folders, SessionID: in.identity.SessionID, RootSessionID: in.chatID,
			SessionScratchRoot: in.scope.SessionScratch, SessionOutputRoot: in.scope.SessionOutput,
		},
		Presentation: hitl.ActionPresentation{Command: sandboxAskCommandSummary(in.command)},
	}
}

func buildControlPlaneCard(
	in controlPlaneReviewInput,
	action hitl.ProposedAction,
	binding confine.ControlPlaneAccessBinding,
	digest string,
) (sandboxAskCard, error) {
	mode, access := gate.ModeRead, pathgrant.AccessRead
	title, impact, consequence := "Read a protected host file", "Read this exact host file once.", "The command can copy the contents of the file."
	allow := "reading " + binding.Path
	if binding.Access == confine.AccessWrite {
		mode, access = gate.ModeWrite, pathgrant.AccessWrite
		title, impact = "Write to a protected host file", "Write to this exact host file once."
		consequence, allow = controlPlaneWriteConsequence(binding.Subject), "writing to "+binding.Path
		if binding.EntryIdentity == "" {
			title, impact = "Create a protected host file", "Create this exact host file and allow one command to write to it."
			allow = "creating and writing to " + binding.Path
		}
	}
	_, decision := gate.Evaluate(gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerConsent |
			gate.ProducerFilePath | gate.ProducerLease | gate.ProducerRule,
		File: &gate.FileTarget{Path: binding.Path, Mode: mode, OutsideRoots: true, ProtectedSubject: true},
	}, gate.PostureStrict)
	option := hitl.CurrentActionOption()
	option.Authority = []hitl.ApprovalAuthorityDelta{
		hitl.ControlPlaneOnceGrantDelta(in.identity, digest, binding),
	}
	canonPath := pathgrant.Canonical(binding.Path)
	if canonPath == "" {
		canonPath = binding.Path
	}
	pathSubject := hitl.ApprovalPathSubject{
		Path:   canonPath,
		Access: access,
		Exact:  true,
	}
	if binding.Path != canonPath {
		pathSubject.Requested = binding.Path
	}
	targetKind, ok := hitl.ApprovalTargetKindControlPlane(binding.Access)
	if !ok {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	subject := hitl.ApprovalSubject{Kind: hitl.ApprovalSubjectPathAccess, Title: title, Targets: []hitl.ApprovalTarget{{
		Kind: targetKind, Label: binding.Path, Details: map[string]any{
			"subject": binding.Subject, "access": binding.Access, "create": binding.EntryIdentity == "",
		},
	}}}
	primary, cited, reasons := hitl.PresentDecision(decision)
	plan, err := hitl.NewApprovalPlanWithPathSubjects(action, hitl.ApprovalStagePreSpawn, subject, hitl.ApprovalPresentation{
		Action: title, Tool: in.tool, Command: action.Presentation.Command, Who: "this command",
		Impact: impact, IfWrong: consequence, AllowLine: allow, Gate: primary, Cited: cited,
	}, reasons, []hitl.ApprovalOption{option}, []hitl.ApprovalPathSubject{pathSubject}, hitl.FaceContext{})
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return sandboxAskCard{Action: action, Title: subject.Title, Plan: plan, Decision: decision}, nil
}

func controlPlaneWriteConsequence(subject confine.ControlPlaneSubject) string {
	switch subject {
	case confine.ControlPlaneRawDisk:
		return "Writing directly to the disk can change data outside the filesystem."
	case confine.ControlPlaneStateTree:
		return "Changes to host settings can affect what agents are allowed to do."
	case confine.ControlPlaneLauncher:
		return "Changing the launcher can affect future starts."
	case confine.ControlPlaneViewStorage:
		return "Changes can alter what a worker sees."
	case confine.ControlPlaneProjectRecovery:
		return "Changes can alter the project's saved recovery data."
	default:
		return "The command can change this host-managed entry."
	}
}
