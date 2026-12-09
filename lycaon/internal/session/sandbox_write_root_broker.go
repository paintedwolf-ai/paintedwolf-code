package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

// WriteRootCheckpointBroker resolves write-root approval plans.
type WriteRootCheckpointBroker struct {
	pathReviewClaims scopedstore.LRU[struct{}]
	Checkpoints      hitl.CheckpointManager
	Store            sessiontree.Reader
	Runtime          *approvalstate.SandboxPathGrantRuntime
	// ReadRuntime holds chat read-path leases, a separate namespace from
	// write roots: a grant in one never covers the other.
	ReadRuntime *approvalstate.SandboxPathGrantRuntime
	Consequence toolapproval.ConsequenceDeriver
	Authority   hitl.ApprovalGate
	// ApprovalsDisabled authorizes the request without a prompt.
	ApprovalsDisabled func(projectDir string) bool
	// Posture reads the ask-line for a project.
	Posture func(projectDir string) gate.Posture
	// Rule returns the effective exact write-root rule.
	Rule func(ctx context.Context, projectID, projectDir, proposedRoot string) (settings.ApprovalRule, bool)
	// Locations supplies sensitive-path matches.
	Locations *sensitivepath.Catalog
	Authz     authzledger.Recorder
}

// posture reads the ask-line for the attributed project.
func (b *WriteRootCheckpointBroker) posture(projectDir string) gate.Posture {
	if b.Posture == nil {
		return gate.DefaultPosture
	}
	return b.Posture(projectDir)
}

// Authorize implements command.SandboxWriteRootGate.
func (b *WriteRootCheckpointBroker) Authorize(ctx context.Context, in command.SandboxWriteRootAsk) (command.SandboxWriteRootResult, error) {
	return b.authorizeWriteRoot(ctx, in, awaitSandboxAsk)
}

type sandboxPathReview func(context.Context, sandboxAskRequest) (sandboxAskResolution, error)

func (b *WriteRootCheckpointBroker) authorizeWriteRoot(ctx context.Context, in command.SandboxWriteRootAsk, review sandboxPathReview) (command.SandboxWriteRootResult, error) {
	var out command.SandboxWriteRootResult
	if b == nil || b.Checkpoints == nil || b.Runtime == nil {
		return out, nil
	}
	var pathSubject pathgrant.Subject
	var subErr error
	switch {
	case in.Subject != nil:
		pathSubject = *in.Subject
	case in.AfterRefusal:
		pathSubject, subErr = pathgrant.BoundaryRefusalSubject(in.ProposedWriteRoot, pathgrant.AccessWrite, in.CreateDirectory)
	default:
		raw := in.ProposedWriteRoot
		if in.CreateDirectory && !strings.HasSuffix(raw, "/") {
			raw += "/"
		}
		pathSubject, subErr = pathgrant.CapabilityRequestSubject(raw, pathgrant.AccessWrite)
	}
	if pathgrant.IsPathTooLong(subErr) {
		return command.SandboxWriteRootResult{
			Denied:            true,
			DenialCause:       isolation.PathDenialPathTooLong,
			ProposedWriteRoot: in.ProposedWriteRoot,
		}, nil
	}
	if subErr != nil {
		return out, nil
	}
	proposed := pathSubject.Path
	if confine.ControlPlaneWriteRootDenied(proposed, in.SessionScratchRoot) {
		if !in.AfterRefusal && !in.CreateDirectory && in.ToolCallID != "" {
			binding, err := confine.CaptureControlPlaneAccess(proposed, confine.AccessWrite, in.ControlPlaneScope)
			if err == nil && binding.ReviewComplete() {
				return b.authorizeControlPlaneWrite(ctx, in, binding, review)
			}
		}
		return command.SandboxWriteRootResult{
			Denied:            true,
			DenialCause:       isolation.PathDenialControlPlanePolicy,
			ProposedWriteRoot: proposed,
		}, nil
	}
	// The invocation's own scratch is already inside its boundary.
	if confine.WithinSessionDirectory(proposed, in.SessionScratchRoot) {
		return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
	}
	subject := confine.ClassifyBlockedWrite(proposed)
	if subject.Kind == confine.WriteSubjectOrdinary {
		// A root granted here must also pass the boundary's granted lane.
		if refused, _ := confine.GrantedWriteRootRefused(proposed); refused {
			return command.SandboxWriteRootResult{
				Denied:            true,
				DenialCause:       isolation.PathDenialControlPlanePolicy,
				ProposedWriteRoot: proposed,
			}, nil
		}
	}
	invokingSessionID, rootSessionID := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	projectDir := strings.TrimSpace(in.ProjectDir)
	roots := []string{}
	if projectDir != "" {
		roots = []string{projectDir}
	}
	grants := b.Runtime.SessionWriteRoots(rootSessionID, in.ProjectID)
	writeRoots, err := confine.WriteRootsForBoundary(in.ProjectID, roots, grants, in.SessionScratchRoot)
	if err != nil {
		return out, err
	}
	inRoots := confine.PathWithinRoots(proposed, writeRoots)
	for _, g := range b.gatePathGrants(rootSessionID, in.ProjectID) {
		if !pathgrant.CoversCanonicalTarget(g, proposed, pathgrant.AccessWrite) {
			continue
		}
		if subject.Kind != confine.WriteSubjectOrdinary && confine.ClassifyBlockedWrite(pathgrant.Canonical(g.Path)).Kind == confine.WriteSubjectOrdinary {
			continue
		}
		return command.SandboxWriteRootResult{
			Authorized:        true,
			ProposedWriteRoot: g.Path,
		}, nil
	}
	if subject.Kind == confine.WriteSubjectOrdinary {
		// Ordinary paths can use a covering chat grant.
		for _, root := range grants {
			if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true}, proposed, pathgrant.AccessWrite) {
				return command.SandboxWriteRootResult{
					Authorized:        true,
					ProposedWriteRoot: root,
				}, nil
			}
		}
		if inRoots {
			return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
		}
	}
	var userRule *gate.UserRule
	var approvalMatches []hitl.ApprovalRuleMatch
	if b.Rule != nil {
		rule, matched := b.Rule(ctx, in.ProjectID, projectDir, proposed)
		if matched && rule.Effect == settings.ApprovalEffectDeny {
			matches := []hitl.ApprovalRuleMatch{approvalRuleMatch(rule)}
			b.recordRuleDeny(ctx, invokingSessionID, in.ProjectDir, "write_root", map[string]any{"proposed_write_root": proposed}, matches)
			return command.SandboxWriteRootResult{
				Denied:            true,
				DenialCause:       isolation.PathDenialApprovalRule,
				DeniedRules:       matches,
				ProposedWriteRoot: proposed,
			}, nil
		}
		if matched && rule.Effect == settings.ApprovalEffectAsk {
			approvalMatches = []hitl.ApprovalRuleMatch{approvalRuleMatch(rule)}
			userRule = &gate.UserRule{
				Category: string(settings.ApprovalCategoryPath),
				Pattern:  rule.Pattern,
				Subject:  proposed,
			}
		}
	}
	if in.CreateDirectory {
		if info, statErr := os.Lstat(proposed); statErr == nil && !info.IsDir() {
			return out, fmt.Errorf("requested write root is not a directory")
		}
	}
	var creations []hitl.ApprovedWriteRootCreation
	if len(pathSubject.Create) > 0 {
		var createErr error
		creations, createErr = hitl.ApprovedCreationsForSubject(pathSubject)
		if createErr != nil && in.CreateDirectory {
			return out, createErr
		}
	}
	// The posture decides whether declared authority needs a prompt.
	target := &gate.FileTarget{
		Path: proposed, Mode: gate.ModeWrite,
		OutsideRoots: !inRoots,
	}
	// Protected subjects ask regardless of root or catalog coverage.
	if pathSubject.Exact || subject.Kind != confine.WriteSubjectOrdinary {
		target.ProtectedSubject = true
	}
	// ClassifyResolved covers sensitive descendants and symlink aliases using the file-write boundary.
	if b.Locations != nil {
		if m, ok := b.Locations.ClassifyResolved(proposed, sensitivepath.ModeWrite); ok {
			target.Sensitive = true
			target.CatalogID = m.ID
			target.CatalogTitle = m.Title
			target.ProtectedSubject = target.ProtectedSubject || m.Protected
		}
	}
	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerConsent |
			gate.ProducerFilePath | gate.ProducerLease | gate.ProducerRule,
		File: target, UserRule: userRule,
	}
	posture := b.posture(projectDir)
	if in.AfterRefusal {
		posture = gate.PostureStrict
	}
	verdict, decision := gate.Evaluate(facts, posture)
	if in.AfterRefusal && verdict != gate.Ask {
		return out, nil
	}

	autoGrant := !in.AfterRefusal && (verdict != gate.Ask || (b.ApprovalsDisabled != nil && b.ApprovalsDisabled(projectDir)))
	if autoGrant && !in.CreateDirectory {
		if b.Authority != nil {
			grant := writeRootChatGrant(hitl.ProposedAction{
				Scope: hitl.ActionScope{
					ProjectID:     in.ProjectID,
					ProjectDir:    projectDir,
					SessionID:     invokingSessionID,
					RootSessionID: rootSessionID,
				},
			}, proposed, subject.Kind == confine.WriteSubjectOrdinary)
			grant.Source = "auto"
			if _, err := b.Authority.ApplyGrant(grant); err != nil {
				return out, err
			}
			b.persistAutoChatGrant(ctx, in.ToolCallID, grant)
		}
		return command.SandboxWriteRootResult{
			Authorized:        true,
			ProposedWriteRoot: proposed,
		}, nil
	}

	return b.raiseWriteRootCard(ctx, review, in, invokingSessionID, rootSessionID, projectDir, pathSubject, subject, decision, approvalMatches, creations)
}

// raiseWriteRootCard builds and awaits a write-root checkpoint.
func (b *WriteRootCheckpointBroker) raiseWriteRootCard(
	ctx context.Context, review sandboxPathReview,
	in command.SandboxWriteRootAsk,
	invokingSessionID, rootSessionID, projectDir string,
	pathSubject pathgrant.Subject,
	subject confine.WriteSubject,
	decision *gate.Decision,
	approvalMatches []hitl.ApprovalRuleMatch,
	creations []hitl.ApprovedWriteRootCreation,
) (command.SandboxWriteRootResult, error) {
	proposed := pathSubject.Path
	reviewKey := proposed
	if in.CreateDirectory && len(creations) > 0 {
		reviewKey = "create-directory:" + proposed
	}
	resolved, err := review(ctx, sandboxAskRequest{
		Gate: b.Runtime, Checkpoints: b.Checkpoints, Authz: b.Authz,
		InvokingSessionID: invokingSessionID, Key: reviewKey, ToolCallID: in.ToolCallID,
		ReservationID: in.ReviewExecutionID,
		ProjectID:     in.ProjectID, Tool: "write_root",
		AskFamily: authzledger.AskFamilyWriteRoot, CheckpointLabel: "write-root",
		BuildCard: func() (sandboxAskCard, error) {
			return b.buildWriteRootCard(in, invokingSessionID, rootSessionID, projectDir, pathSubject, subject, decision, approvalMatches, creations)
		},
	})
	if err != nil || !resolved.Answered {
		return command.SandboxWriteRootResult{}, err
	}
	cause := resolved.DenialCause
	if resolved.Denied && cause == isolation.PathDenialNone {
		if resolved.HumanDeclined {
			cause = isolation.PathDenialUserDeclined
		} else {
			cause = isolation.PathDenialNonHumanRejected
		}
	}
	return command.SandboxWriteRootResult{
		Raised:             resolved.Raised,
		Authorized:         resolved.Authorized,
		Denied:             resolved.Denied,
		DenialCause:        cause,
		ApprovalResolvedBy: resolved.ResolvedBy,
		ProposedWriteRoot:  proposed,
		UserGuidance:       resolved.UserGuidance,
	}, nil
}

type writeRootCardCopy struct {
	targetKind, subjectTitle, impactLine, ifWrongLine, allowLine string
}

func writeRootCardCopyFor(subject confine.WriteSubject, proposed string, protectedWithin []string) writeRootCardCopy {
	out := writeRootCardCopy{
		targetKind:   "write_root",
		subjectTitle: "Allow write access",
		impactLine:   "Allow future commands in this chat to write within the listed root.",
		ifWrongLine:  "Programs can create or modify files anywhere under this root.",
		allowLine:    "writes within " + proposed,
	}
	if subject.Kind == confine.WriteSubjectOrdinary && len(protectedWithin) > 0 {
		// Catalogued credential paths stay denied inside the root; say so.
		out.ifWrongLine = "Programs can create or modify files anywhere under this root, " +
			"except credential files inside, which stay protected and are not part of this grant."
	}
	switch subject.Kind {
	case confine.WriteSubjectOrdinary:
	case confine.WriteSubjectCredentialStore:
		// Credential asks name the file, not a write-root directory.
		out.targetKind = "credential_file"
		out.subjectTitle = "Allow this credential file to be rewritten"
		out.impactLine = "Allow this chat to rewrite this one credential file."
		out.ifWrongLine = "The stored login in this file can be replaced. Nothing else in the directory is granted."
		out.allowLine = "rewriting " + proposed
	case confine.WriteSubjectKeyMaterial:
		out.targetKind = "key_material"
		out.subjectTitle = "Allow writes to key material"
		out.impactLine = "Allow this chat to write to this key-material path for the rest of the chat."
		out.ifWrongLine = "Keys here authenticate as you. A program that writes them can replace or add credentials that act as this machine."
		out.allowLine = "writes to " + proposed
	}
	return out
}

func (b *WriteRootCheckpointBroker) buildWriteRootCard(
	in command.SandboxWriteRootAsk,
	invokingSessionID, rootSessionID, projectDir string,
	pathSubject pathgrant.Subject,
	subject confine.WriteSubject,
	decision *gate.Decision,
	approvalMatches []hitl.ApprovalRuleMatch,
	creations []hitl.ApprovedWriteRootCreation,
) (sandboxAskCard, error) {
	proposed := pathSubject.Path
	summary := sandboxAskCommandSummary(in.Command)
	toolName := strings.TrimSpace(in.ToolName)
	var band api.ConsequenceBand
	var code api.ConsequenceCode
	if b.Consequence != nil {
		band, code = b.Consequence.WriteRoot(proposed)
	}
	grantAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "write_root",
			Args: map[string]any{"proposed_write_root": proposed},
		},
		Scope: hitl.ActionScope{
			ProjectID:     in.ProjectID,
			ProjectDir:    projectDir,
			SessionID:     invokingSessionID,
			RootSessionID: rootSessionID,
		},
		Execution: hitl.ActionExecution{
			Contained: hitl.ContainedForAction(hitl.ActionConfineInputs{
				ProjectID:         in.ProjectID,
				Roots:             projectRoots(projectDir),
				OverlayWriteRoots: b.Runtime.SessionWriteRoots(rootSessionID, in.ProjectID),
				PathGrants:        b.gatePathGrants(rootSessionID, in.ProjectID),
			}),
		},
	}
	var grantOffers []hitl.ApprovalGrantOffer
	if b.Authority != nil && subject.Kind == confine.WriteSubjectOrdinary && !in.CreateDirectory {
		grantOffers = b.Authority.GrantOffers(grantAction, &hitl.ApprovalResult{Decision: decision})
	}
	protectedWithin := confine.ProtectedPathsWithin(proposed)
	card := writeRootCardCopyFor(subject, proposed, protectedWithin)
	details := map[string]any{
		"blocked_path": proposed,
	}
	if in.CreateDirectory && len(creations) > 0 {
		details["creates_folder"] = true
		card.subjectTitle = "Create folder and allow writes"
		card.impactLine = "Create " + proposed + " as a private folder and allow this chat to write within it."
		card.allowLine = "creating " + proposed + " and writing within it for this chat"
	} else if len(creations) > 0 {
		details["creates_entries"] = pathSubject.Create
	}
	if pathSubject.Requested != "" {
		details["requested_as"] = pathSubject.Requested
	}
	if len(protectedWithin) > 0 {
		details["protected_paths_within"] = protectedWithin
	}
	target := hitl.ApprovalTarget{Kind: card.targetKind, Label: proposed, Details: details}
	chatGrant := writeRootChatGrant(grantAction, proposed, subject.Kind == confine.WriteSubjectOrdinary)
	chatDelta := hitl.ApprovalAuthorityDelta{
		Kind:              hitl.AuthorityGenericGrant,
		Grant:             &chatGrant,
		CreateDirectories: creations,
	}
	if len(grantOffers) == 0 {
		grantOffers = []hitl.ApprovalGrantOffer{{
			ID: chatGrant.ID, Rung: hitl.ApprovalRungChat, Scope: hitl.ApprovalGrantScopeChat,
			Title: chatGrant.Title, Coverage: chatGrant.Coverage, ExpiresWhen: chatGrant.ExpiresWhen,
			ReaskWhen: chatGrant.ReaskWhen, Subject: gate.ReusePredicate, Grant: chatGrant,
			Authority: []hitl.ApprovalAuthorityDelta{chatDelta},
		}}
	}
	options := make([]hitl.ApprovalOption, 0, len(grantOffers))
	for _, offer := range grantOffers {
		options = append(options, hitl.GrantOption(offer))
	}
	if !in.CreateDirectory {
		options = append(options, hitl.QuietOptions(grantAction, decision, nil, func(key string) bool {
			if b.Authority == nil {
				return false
			}
			_, live := b.Authority.AskQuietLive(grantAction.Scope.ChatSession(), key)
			return live
		})...)
	}
	primaryGate, cited, reasons := hitl.PresentDecision(decision)
	plan, err := hitl.NewApprovalPlan(grantAction, hitl.ApprovalStagePreSpawn, hitl.ApprovalSubject{
		Kind: hitl.ApprovalSubjectWriteRootSet, Title: card.subjectTitle, Targets: []hitl.ApprovalTarget{target},
	}, hitl.ApprovalPresentation{
		Action: "Sandbox write access", Tool: toolName, Command: summary,
		Impact:          card.impactLine,
		Who:             "this chat and its workers",
		IfWrong:         card.ifWrongLine,
		AllowLine:       card.allowLine,
		Gate:            primaryGate,
		Cited:           cited,
		ApprovalRules:   approvalMatches,
		ConsequenceBand: string(band), ConsequenceCode: string(code),
	}, reasons, options, hitl.FaceContext{})
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return sandboxAskCard{
		Action: grantAction, Title: card.subjectTitle, Plan: plan,
		Decision: decision, ApprovalMatches: approvalMatches,
	}, nil
}

func approvalRuleMatch(rule settings.ApprovalRule) hitl.ApprovalRuleMatch {
	return hitl.ApprovalRuleMatch{
		Category: string(rule.Category), Pattern: rule.Pattern, Effect: string(rule.Effect),
		UnitID: rule.Source.UnitID, PackID: rule.Source.PackID, Scope: string(rule.Source.Scope),
	}
}

// recordRuleDeny records a declared path a deny rule refused before any card.
func (b *WriteRootCheckpointBroker) recordRuleDeny(
	ctx context.Context,
	sessionID, projectDir, tool string,
	args map[string]any,
	matches []hitl.ApprovalRuleMatch,
) {
	if b == nil || b.Authz == nil {
		return
	}
	citations := make([]authzledger.ApprovalRuleCitation, 0, len(matches))
	for _, match := range matches {
		citations = append(citations, authzledger.ApprovalRuleCitation{
			Category: match.Category, Pattern: match.Pattern, Effect: match.Effect,
			UnitID: match.UnitID, PackID: match.PackID, Scope: match.Scope,
		})
	}
	b.Authz.AppendToolDenied(ctx, authzledger.ToolDeniedRecord{
		SessionID: sessionID, Tool: tool, ProjectDir: projectDir, Args: args,
		BlockReason: hitl.CodeApprovalRuleDenied, RejectCode: hitl.CodeApprovalRuleDenied,
		ApprovalRules: citations,
	})
}

func writeRootChatGrant(action hitl.ProposedAction, root string, tree bool) hitl.ApprovalGrant {
	root = pathgrant.Canonical(root)
	shape := "exact"
	if tree {
		shape = "tree"
	}
	raw := strings.Join([]string{
		string(hitl.ApprovalGrantScopeChat), hitl.ApprovalGrantCategoryPath,
		root, string(pathgrant.AccessWrite), shape, action.Scope.ChatSession(),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hitl.ApprovalGrant{
		ID: "grant_" + hex.EncodeToString(sum[:8]), Scope: hitl.ApprovalGrantScopeChat,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  root,
			Path:     &pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: tree},
		},
		ChatSessionID: action.Scope.ChatSession(), ProjectID: action.Scope.ProjectID, ProjectDir: action.Scope.ProjectDir,
		Title: hitl.TitleAllowForThisChat, Coverage: "writes within `" + root + "`",
		GrantedAt: time.Now().UTC(), ExpiresWhen: hitl.ExpiresWhenChatDeleted,
		ReaskWhen: "a different write root is needed", Source: "checkpoint",
	}
}

func resolvedUserGuidance(final *hitl.CheckpointResponse) string {
	if final == nil || final.Result == nil || final.Status != hitl.DecisionStatusRejected || final.ResolvedBy != authzledger.ResolvedByHuman {
		return ""
	}
	return strings.TrimSpace(final.Result.Comments)
}

// gatePathGrants returns the authority's active path grants for a chat and project.
func (b *WriteRootCheckpointBroker) gatePathGrants(rootSessionID, projectID string) []pathgrant.Path {
	provider, ok := b.Authority.(interface {
		PathGrants(session, project string) []pathgrant.Path
	})
	if !ok {
		return nil
	}
	return provider.PathGrants(rootSessionID, projectID)
}

func (b *WriteRootCheckpointBroker) persistAutoChatGrant(ctx context.Context, toolCallID string, grant hitl.ApprovalGrant) {
	if b == nil || b.Checkpoints == nil {
		return
	}
	recorder, ok := b.Checkpoints.(interface {
		RecordChatGrant(context.Context, string, hitl.ApprovalGrant) error
	})
	if !ok {
		return
	}
	sourceID := "auto"
	if id := strings.TrimSpace(toolCallID); id != "" {
		sourceID = "auto:" + id
	}
	_ = recorder.RecordChatGrant(ctx, sourceID, grant)
}

func (b *WriteRootCheckpointBroker) sessionProjectID(ctx context.Context, rootSessionID string) string {
	if b == nil || b.Store == nil || strings.TrimSpace(rootSessionID) == "" {
		return ""
	}
	sess, err := b.Store.Get(ctx, rootSessionID)
	if err != nil || sess == nil {
		return ""
	}
	return strings.TrimSpace(sess.ProjectID)
}

// SessionWriteRoots returns live write grants for the chat session and its project.
func (b *WriteRootCheckpointBroker) SessionWriteRoots(ctx context.Context, sessionID, parentSessionID string) []string {
	if b == nil || b.Runtime == nil {
		return nil
	}
	_, rootSessionID := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	return b.Runtime.SessionWriteRoots(rootSessionID, b.sessionProjectID(ctx, rootSessionID))
}

// SessionWriteRootsForProject returns live write grants for the chat session and explicit project.
func (b *WriteRootCheckpointBroker) SessionWriteRootsForProject(ctx context.Context, sessionID, parentSessionID, projectID string) []string {
	if b == nil || b.Runtime == nil {
		return nil
	}
	_, rootSessionID := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	if strings.TrimSpace(projectID) == "" {
		projectID = b.sessionProjectID(ctx, rootSessionID)
	}
	return b.Runtime.SessionWriteRoots(rootSessionID, projectID)
}

// projectRoots is the write-jail root set a write-root card is reviewed under.
func projectRoots(projectDir string) []string {
	if strings.TrimSpace(projectDir) == "" {
		return nil
	}
	return []string{projectDir}
}
