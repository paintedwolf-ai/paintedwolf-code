package session

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/session/approvalstate"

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
	pathSubject, unusable, ok := readPathAskSubject(in)
	if !ok {
		return unusable, nil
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
	invokingSessionID, rootSessionID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return command.SandboxReadPathResult{}, err
	}
	projectDir := strings.TrimSpace(in.ProjectDir)
	// Deny rules apply before any shortcut; an unevaluated rule set grants nothing.
	denied, err := b.denyingRules(ctx, in.Files, proposed, hitl.ActionScope{
		ProjectID: in.ProjectID, ProjectDir: projectDir, SessionID: invokingSessionID, RootSessionID: rootSessionID,
	})
	if err != nil {
		return out, err
	}
	if len(denied) > 0 {
		b.recordRuleDeny(ctx, invokingSessionID, projectDir, "read_path", map[string]any{"proposed_read_path": proposed}, denied)
		return command.SandboxReadPathResult{
			Denied:           true,
			DenialCause:      isolation.PathDenialApprovalRule,
			DeniedRules:      denied,
			ProposedReadPath: proposed,
		}, nil
	}
	if !b.readPathNeedsApproval(proposed, in.ReadDenyPaths, in.ControlPlaneScope.Roots) {
		// No protection covers this read; the declaration needs no grant.
		return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
	}
	if b.hasCoveringReadGrant(rootSessionID, in.ProjectID, proposed) {
		return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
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
			grant := autoPathChatGrant(hitl.ProposedAction{
				Scope: hitl.ActionScope{
					ProjectID:     in.ProjectID,
					ProjectDir:    projectDir,
					SessionID:     invokingSessionID,
					RootSessionID: rootSessionID,
				},
			}, proposed, pathgrant.AccessRead, false)
			if _, err := b.Authority.ApplyGrant(grant); err != nil {
				return out, err
			}
			b.persistAutoChatGrant(ctx, in.ToolCallID, grant)
		}
		return command.SandboxReadPathResult{Authorized: true, ProposedReadPath: proposed}, nil
	}
	return b.raiseReadPathCard(ctx, review, in, invokingSessionID, rootSessionID, projectDir, pathSubject, decision)
}

// denyingRules returns the person's rules that refuse the path, judged where it
// lies among the caller's folders.
func (b *WriteRootCheckpointBroker) denyingRules(ctx context.Context, files tools.FilePlacer, path string, scope hitl.ActionScope) ([]hitl.ApprovalRuleMatch, error) {
	if b.Authority == nil {
		return nil, nil
	}
	scope.Folders = files.Folders()
	result, err := b.Authority.Evaluate(ctx, hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Files: []string{path}, Places: []projectroot.FilePlaces{{Own: files.Of(path)}}},
		Scope:      scope,
	})
	if err != nil || result == nil || !result.Denied {
		return nil, err
	}
	return slices.Clone(result.MatchedRules), nil
}

// readPathAskSubject builds the reviewed subject. ok is false when the
// request names no usable path; the result then refuses a path past the
// length limit and otherwise leaves the request unauthorized.
func readPathAskSubject(in command.SandboxReadPathAsk) (pathgrant.Subject, command.SandboxReadPathResult, bool) {
	if in.Subject != nil {
		return *in.Subject, command.SandboxReadPathResult{}, true
	}
	var subject pathgrant.Subject
	var err error
	if in.AfterRefusal {
		subject, err = pathgrant.BoundaryRefusalSubject(in.ProposedReadPath, pathgrant.AccessRead, false)
	} else {
		subject, err = pathgrant.CapabilityRequestSubject(in.ProposedReadPath, pathgrant.AccessRead)
	}
	switch {
	case pathgrant.IsPathTooLong(err):
		return pathgrant.Subject{}, command.SandboxReadPathResult{
			Denied:           true,
			DenialCause:      isolation.PathDenialPathTooLong,
			ProposedReadPath: in.ProposedReadPath,
		}, false
	case err != nil:
		return pathgrant.Subject{}, command.SandboxReadPathResult{}, false
	}
	return subject, command.SandboxReadPathResult{}, true
}

// readPathNeedsApproval reports whether path is protected from the call. own are
// the folders the call works in: the host keeps a worker out of the folder of all
// worker branches, which leaves its own branch open. No other protection does.
func (b *WriteRootCheckpointBroker) readPathNeedsApproval(path string, deniedPaths, own []string) bool {
	if confine.KeyMaterialPath(path) {
		return true
	}
	ownBranch := slices.ContainsFunc(own, func(root string) bool {
		root = pathgrant.Canonical(root)
		return root != "" && confine.PathAtOrUnder(path, root)
	})
	managed := confine.WorkerReadDenyRoots(true)
	for _, denied := range deniedPaths {
		canonDenied := pathgrant.Canonical(denied)
		if canonDenied == "" || ownBranch && slices.Contains(managed, denied) {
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
	_, rootSessionID, err := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	if err != nil {
		return nil
	}
	return b.ReadRuntime.SessionWriteRoots(rootSessionID, b.sessionProjectID(ctx, rootSessionID))
}

func (b *WriteRootCheckpointBroker) hasCoveringReadGrant(rootSessionID, projectID, proposed string) bool {
	if provider, ok := b.Authority.(interface {
		PathGrants(session, project string) []pathgrant.Path
	}); ok {
		protectedTarget := confine.ClassifyBlockedWrite(proposed).Kind == confine.WriteSubjectKeyMaterial
		for _, g := range provider.PathGrants(rootSessionID, projectID) {
			if !pathgrant.CoversCanonicalTarget(g, proposed, pathgrant.AccessRead) {
				continue
			}
			if protectedTarget && confine.ClassifyBlockedWrite(pathgrant.Canonical(g.Path)).Kind == confine.WriteSubjectOrdinary {
				continue
			}
			return true
		}
	}
	for _, root := range b.ReadRuntime.SessionWriteRoots(rootSessionID, projectID) {
		if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: root, Access: pathgrant.AccessRead, Tree: false}, proposed, pathgrant.AccessRead) {
			return true
		}
	}
	return false
}

// raiseReadPathCard builds and awaits a read-path checkpoint.
func (b *WriteRootCheckpointBroker) raiseReadPathCard(
	ctx context.Context, review sandboxPathReview,
	in command.SandboxReadPathAsk,
	invokingSessionID, rootSessionID, projectDir string,
	pathSubject pathgrant.Subject,
	decision *gate.Decision,
) (command.SandboxReadPathResult, error) {
	proposed := pathSubject.Path
	reviewKey, keyErr := approvalstate.ReadPathAskKey(proposed)
	if keyErr != nil {
		return command.SandboxReadPathResult{}, keyErr
	}
	if !in.AfterRefusal {
		defer b.ReadRuntime.EnterAsk(invokingSessionID, reviewKey)()
	}
	resolved, err := review(ctx, sandboxAskRequest{
		Gate: b.ReadRuntime, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: invokingSessionID, Key: reviewKey, ToolCallID: in.ToolCallID,
		ProjectID: in.ProjectID, Tool: "read_path",
		AskFamily: authzledger.AskFamilyReadPath, CheckpointLabel: "read-path",
		AlreadyAuthorized: func() bool {
			return b.hasCoveringReadGrant(rootSessionID, in.ProjectID, proposed)
		},
		BuildCard: func() (sandboxAskCard, error) {
			return b.buildReadPathCard(in, invokingSessionID, rootSessionID, projectDir, pathSubject, decision)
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
	invokingSessionID, rootSessionID, projectDir string,
	pathSubject pathgrant.Subject,
	decision *gate.Decision,
) (sandboxAskCard, error) {
	proposed := pathSubject.Path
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
	var band api.ConsequenceBand
	var code api.ConsequenceCode
	if b.Consequence != nil {
		band, code = b.Consequence.WriteRoot(proposed)
	}
	plan, err := hitl.PathAccessPlan(
		[]pathgrant.Subject{pathSubject},
		grantAction,
		hitl.WithPathDecision(decision),
		hitl.WithPathPresentation(strings.TrimSpace(in.ToolName), summary, band, code, nil),
		hitl.WithPathAfterRefusal(in.AfterRefusal),
	)
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return sandboxAskCard{Action: grantAction, Title: plan.Subject.Title, Plan: plan, Decision: decision}, nil
}
