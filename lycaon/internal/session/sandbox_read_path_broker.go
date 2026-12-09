package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"

	"github.com/lycaon/lycaon/pkg/api"
)

// AuthorizeRead grants protected reads and silently denies control-plane reads.
func (b *WriteRootCheckpointBroker) AuthorizeRead(ctx context.Context, in command.SandboxReadPathAsk) (command.SandboxReadPathResult, error) {
	return b.authorizeReadPath(ctx, in, awaitSandboxAsk)
}

func (b *WriteRootCheckpointBroker) authorizeReadPath(ctx context.Context, in command.SandboxReadPathAsk, review sandboxPathReview) (command.SandboxReadPathResult, error) {
	var out command.SandboxReadPathResult
	if b == nil || b.Checkpoints == nil || b.ReadRuntime == nil {
		return out, nil
	}
	var pathSubject pathgrant.Subject
	var subErr error
	switch {
	case in.Subject != nil:
		pathSubject = *in.Subject
	case in.AfterRefusal:
		pathSubject, subErr = pathgrant.BoundaryRefusalSubject(in.ProposedReadPath, pathgrant.AccessRead, false)
	default:
		pathSubject, subErr = pathgrant.CapabilityRequestSubject(in.ProposedReadPath, pathgrant.AccessRead)
	}
	if pathgrant.IsPathTooLong(subErr) {
		return command.SandboxReadPathResult{
			Denied:           true,
			DenialCause:      isolation.PathDenialPathTooLong,
			ProposedReadPath: in.ProposedReadPath,
		}, nil
	}
	if subErr != nil {
		return out, nil
	}
	proposed := pathSubject.Path
	if confine.ControlPlanePathDenied(proposed, false, in.SessionScratchRoot, in.SessionOutputRoot) {
		if !in.AfterRefusal && in.ToolCallID != "" {
			binding, err := confine.CaptureControlPlaneAccess(proposed, confine.AccessRead, in.ControlPlaneScope)
			if err == nil {
				return b.authorizeControlPlaneRead(ctx, in, binding, review)
			}
		}
		return command.SandboxReadPathResult{
			Denied:           true,
			DenialCause:      isolation.PathDenialControlPlanePolicy,
			ProposedReadPath: proposed,
		}, nil
	}
	if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: in.SessionScratchRoot, Access: pathgrant.AccessRead, Tree: true}, proposed, pathgrant.AccessRead) {
		return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
	}
	invokingSessionID, rootSessionID := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	projectDir := strings.TrimSpace(in.ProjectDir)
	// Deny rules apply before any shortcut; an unevaluated rule set grants nothing.
	if b.Authority != nil {
		evalRes, err := b.Authority.Evaluate(ctx, hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Files: []string{proposed}},
			Scope:      hitl.ActionScope{ProjectID: in.ProjectID, ProjectDir: projectDir, SessionID: invokingSessionID, RootSessionID: rootSessionID},
		})
		if err != nil {
			return out, err
		}
		if evalRes != nil && evalRes.Denied && len(evalRes.MatchedRules) > 0 {
			matches := append([]hitl.ApprovalRuleMatch(nil), evalRes.MatchedRules...)
			b.recordRuleDeny(ctx, invokingSessionID, projectDir, "read_path", map[string]any{"proposed_read_path": proposed}, matches)
			return command.SandboxReadPathResult{
				Denied:           true,
				DenialCause:      isolation.PathDenialApprovalRule,
				DeniedRules:      matches,
				ProposedReadPath: proposed,
			}, nil
		}
	}
	if !b.readPathNeedsApproval(proposed, in.ReadDenyPaths) {
		// No protection covers this read; the declaration needs no grant.
		return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
	}
	if provider, ok := b.Authority.(interface {
		PathGrants(session, project string) []pathgrant.Path
	}); ok {
		protectedTarget := confine.ClassifyBlockedWrite(proposed).Kind == confine.WriteSubjectKeyMaterial
		for _, g := range provider.PathGrants(rootSessionID, in.ProjectID) {
			if !pathgrant.CoversCanonicalTarget(g, proposed, pathgrant.AccessRead) {
				continue
			}
			if protectedTarget && confine.ClassifyBlockedWrite(pathgrant.Canonical(g.Path)).Kind == confine.WriteSubjectOrdinary {
				continue
			}
			return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
		}
	}
	for _, root := range b.ReadRuntime.SessionWriteRoots(rootSessionID, in.ProjectID) {
		if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: root, Access: pathgrant.AccessRead, Tree: false}, proposed, pathgrant.AccessRead) {
			return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
		}
	}
	target := &gate.FileTarget{
		Path: proposed, Mode: gate.ModeRead,
		OutsideRoots: true, ProtectedSubject: true,
	}
	if b.Locations != nil {
		if m, ok := b.Locations.ClassifyResolved(proposed, sensitivepath.ModeRead); ok {
			target.Sensitive = true
			target.CatalogID = m.ID
			target.CatalogTitle = m.Title
		}
	}
	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerConsent |
			gate.ProducerFilePath | gate.ProducerLease | gate.ProducerRule,
		File: target,
	}
	posture := b.posture(projectDir)
	if in.AfterRefusal {
		posture = gate.PostureStrict
	}
	verdict, decision := gate.Evaluate(facts, posture)
	if in.AfterRefusal && verdict != gate.Ask {
		return out, nil
	}

	autoGrant := !in.AfterRefusal && verdict != gate.Ask
	if !in.AfterRefusal && b.ApprovalsDisabled != nil && b.ApprovalsDisabled(projectDir) {
		autoGrant = true
	}
	if autoGrant {
		if b.Authority != nil {
			grant := readPathChatGrant(hitl.ProposedAction{
				Scope: hitl.ActionScope{
					ProjectID:     in.ProjectID,
					ProjectDir:    projectDir,
					SessionID:     invokingSessionID,
					RootSessionID: rootSessionID,
				},
			}, proposed)
			grant.Source = "auto"
			if _, err := b.Authority.ApplyGrant(grant); err != nil {
				return out, err
			}
			b.persistAutoChatGrant(ctx, in.ToolCallID, grant)
		}
		return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
	}
	return b.raiseReadPathCard(ctx, review, in, invokingSessionID, rootSessionID, projectDir, proposed, decision)
}

func (b *WriteRootCheckpointBroker) readPathNeedsApproval(path string, deniedPaths []string) bool {
	if confine.KeyMaterialPath(path) {
		return true
	}
	for _, denied := range deniedPaths {
		canonDenied := pathgrant.Canonical(denied)
		if canonDenied == "" {
			continue
		}
		if confine.PathAtOrUnder(path, canonDenied) || confine.PathAtOrUnder(canonDenied, path) {
			return true
		}
	}
	if b.Locations != nil {
		if match, ok := b.Locations.ClassifyResolved(path, sensitivepath.ModeRead); ok && match.Protected {
			return true
		}
	}
	return false
}

// SessionReadPaths returns live read grants for the chat session and its project.
func (b *WriteRootCheckpointBroker) SessionReadPaths(ctx context.Context, sessionID, parentSessionID string) []string {
	if b == nil || b.ReadRuntime == nil {
		return nil
	}
	_, rootSessionID := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	return b.ReadRuntime.SessionWriteRoots(rootSessionID, b.sessionProjectID(ctx, rootSessionID))
}

// SessionReadPathsForProject returns live read grants for the chat session and explicit project.
func (b *WriteRootCheckpointBroker) SessionReadPathsForProject(ctx context.Context, sessionID, parentSessionID, projectID string) []string {
	if b == nil || b.ReadRuntime == nil {
		return nil
	}
	_, rootSessionID := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	if strings.TrimSpace(projectID) == "" {
		projectID = b.sessionProjectID(ctx, rootSessionID)
	}
	return b.ReadRuntime.SessionWriteRoots(rootSessionID, projectID)
}

// raiseReadPathCard builds and awaits a read-path checkpoint.
func (b *WriteRootCheckpointBroker) raiseReadPathCard(
	ctx context.Context, review sandboxPathReview,
	in command.SandboxReadPathAsk,
	invokingSessionID, rootSessionID, projectDir, proposed string,
	decision *gate.Decision,
) (command.SandboxReadPathResult, error) {
	resolved, err := review(ctx, sandboxAskRequest{
		Gate: b.ReadRuntime, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: invokingSessionID, Key: proposed, ToolCallID: in.ToolCallID,
		ProjectID: in.ProjectID, Tool: "read_path",
		AskFamily: authzledger.AskFamilyReadPath, CheckpointLabel: "read-path",
		BuildCard: func() (sandboxAskCard, error) {
			return b.buildReadPathCard(in, invokingSessionID, rootSessionID, projectDir, proposed, decision)
		},
	})
	if err != nil || !resolved.Answered {
		return command.SandboxReadPathResult{}, err
	}
	cause := resolved.DenialCause
	if resolved.Denied && cause == isolation.PathDenialNone {
		if resolved.HumanDeclined {
			cause = isolation.PathDenialUserDeclined
		} else {
			cause = isolation.PathDenialNonHumanRejected
		}
	}
	return command.SandboxReadPathResult{
		Raised: resolved.Raised, Authorized: resolved.Authorized, Denied: resolved.Denied,
		DenialCause: cause, ApprovalResolvedBy: resolved.ResolvedBy,
		ProposedReadPath: proposed, UserGuidance: resolved.UserGuidance,
	}, nil
}

func (b *WriteRootCheckpointBroker) buildReadPathCard(
	in command.SandboxReadPathAsk,
	invokingSessionID, rootSessionID, projectDir, proposed string,
	decision *gate.Decision,
) (sandboxAskCard, error) {
	summary := sandboxAskCommandSummary(in.Command)
	grantAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "read_path",
			Args: map[string]any{"proposed_read_path": proposed},
		},
		Scope: hitl.ActionScope{
			ProjectID:     in.ProjectID,
			ProjectDir:    projectDir,
			SessionID:     invokingSessionID,
			RootSessionID: rootSessionID,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForAction(hitl.ActionConfineInputs{
				ProjectID: in.ProjectID,
				Roots:     projectRoots(projectDir),
			}),
		},
	}
	chatGrant := readPathChatGrant(grantAction, proposed)
	chatDelta := hitl.ApprovalAuthorityDelta{
		Kind: hitl.AuthorityGenericGrant, Grant: &chatGrant,
	}
	options := []hitl.ApprovalOption{hitl.GrantOption(hitl.ApprovalGrantOffer{
		ID: chatGrant.ID, Rung: hitl.ApprovalRungChat, Scope: hitl.ApprovalGrantScopeChat,
		Title: chatGrant.Title, Coverage: chatGrant.Coverage, ExpiresWhen: chatGrant.ExpiresWhen,
		ReaskWhen: chatGrant.ReaskWhen, Subject: gate.ReusePredicate, Grant: chatGrant,
		Authority: []hitl.ApprovalAuthorityDelta{chatDelta},
	})}
	subjectTitle := "Allow reading a protected path"
	target := hitl.ApprovalTarget{Kind: "read_path", Label: proposed}
	var band api.ConsequenceBand
	var code api.ConsequenceCode
	if b.Consequence != nil {
		band, code = b.Consequence.WriteRoot(proposed)
	}
	primaryGate, cited, reasons := hitl.PresentDecision(decision)
	plan, err := hitl.NewApprovalPlan(grantAction, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectReadPathSet, Title: subjectTitle, Targets: []hitl.ApprovalTarget{target},
	}, hitl.ApprovalPresentation{
		Action: "Sandbox read access", Tool: strings.TrimSpace(in.ToolName), Command: summary,
		Impact:          "Allow this chat to read this protected path.",
		Who:             "this chat and its workers",
		IfWrong:         "Anything that reads this path can copy its contents.",
		AllowLine:       "reading " + proposed,
		Gate:            primaryGate,
		Cited:           cited,
		ConsequenceBand: string(band), ConsequenceCode: string(code),
	}, reasons, options, hitl.FaceContext{})
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return sandboxAskCard{Action: grantAction, Title: subjectTitle, Plan: plan, Decision: decision}, nil
}

func readPathChatGrant(action hitl.ProposedAction, path string) hitl.ApprovalGrant {
	path = pathgrant.Canonical(path)
	raw := strings.Join([]string{
		string(hitl.ApprovalGrantScopeChat), hitl.ApprovalGrantCategoryPath,
		path, string(pathgrant.AccessRead), "exact", action.Scope.ChatSession(),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hitl.ApprovalGrant{
		ID: "grant_" + hex.EncodeToString(sum[:8]), Scope: hitl.ApprovalGrantScopeChat,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  path,
			Path:     &pathgrant.Path{Path: path, Access: pathgrant.AccessRead, Tree: false},
		},
		ChatSessionID: action.Scope.ChatSession(), ProjectID: action.Scope.ProjectID, ProjectDir: action.Scope.ProjectDir,
		Title: hitl.TitleAllowForThisChat, Coverage: "reading `" + path + "`",
		GrantedAt: time.Now().UTC(), ExpiresWhen: hitl.ExpiresWhenChatDeleted,
		ReaskWhen: "a different protected path is needed", Source: "checkpoint",
	}
}
