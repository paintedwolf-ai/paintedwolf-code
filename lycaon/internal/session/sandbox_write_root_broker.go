package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/authzledger"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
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
	activeAsksMu     sync.Mutex
	activeAsks       map[string]int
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
	// Rules returns the path rules that decide about a path for a call: one
	// that denies, or every one that asks.
	Rules func(ctx context.Context, call hitl.ActionScope, path string) []settings.ApprovalRule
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

func (b *WriteRootCheckpointBroker) trackActiveAsk(sessionID, key string) func() {
	if b == nil || key == "" {
		return func() {}
	}
	k := sessionID + "\x00" + key
	b.activeAsksMu.Lock()
	if b.activeAsks == nil {
		b.activeAsks = make(map[string]int)
	}
	b.activeAsks[k]++
	b.activeAsksMu.Unlock()
	return func() {
		b.activeAsksMu.Lock()
		if b.activeAsks[k] <= 1 {
			delete(b.activeAsks, k)
		} else {
			b.activeAsks[k]--
		}
		b.activeAsksMu.Unlock()
	}
}

func (b *WriteRootCheckpointBroker) hasActiveAsk(sessionID, key string) bool {
	if b == nil || key == "" {
		return false
	}
	k := sessionID + "\x00" + key
	b.activeAsksMu.Lock()
	active := b.activeAsks[k] > 0
	b.activeAsksMu.Unlock()
	return active
}

func (b *WriteRootCheckpointBroker) pathRules(ctx context.Context, call hitl.ActionScope, path string) []settings.ApprovalRule {
	if b.Rules == nil {
		return nil
	}
	return b.Rules(ctx, call, path)
}

// askedRules is what a card says about the ask rules for path.
func askedRules(rules []settings.ApprovalRule, path string) ([]gate.UserRule, []hitl.ApprovalRuleMatch) {
	var asked []gate.UserRule
	var matches []hitl.ApprovalRuleMatch
	for _, rule := range rules {
		asked = append(asked, gate.UserRule{Category: string(settings.ApprovalCategoryPath), Pattern: rule.Pattern, Subject: path})
		matches = append(matches, approvalRuleMatch(rule))
	}
	return asked, matches
}

// answersGuard reports whether the approval of granted was given for what the
// person protects. Its card named each of the rules, and granted is itself
// under one. It is in the protected location or a folder around it, whose card
// names the location.
func (b *WriteRootCheckpointBroker) answersGuard(ctx context.Context, call hitl.ActionScope, granted pathgrant.Path, rules []hitl.ApprovalRuleMatch, location *sensitivepath.Match) bool {
	if len(rules) > 0 && (!granted.Answers(hitl.PathRulePatterns(rules)) || len(b.pathRules(ctx, call, pathgrant.Canonical(granted.Path))) == 0) {
		return false
	}
	if location == nil || !location.Protected {
		return true
	}
	m, ok := b.Locations.ClassifyResolved(granted.Path, sensitivepath.ModeWrite)
	return ok && m.ID == location.ID
}

// Authorize implements command.SandboxWriteRootGate.
func (b *WriteRootCheckpointBroker) Authorize(ctx context.Context, in command.SandboxWriteRootAsk) (command.SandboxWriteRootResult, error) {
	return b.authorizeWriteRoot(ctx, in, awaitSandboxAsk)
}

type sandboxPathReview func(context.Context, sandboxAskRequest) (sandboxAskResolution, error)

func (b *WriteRootCheckpointBroker) authorizeWriteRoot(ctx context.Context, in command.SandboxWriteRootAsk, review sandboxPathReview) (out command.SandboxWriteRootResult, err error) {
	if b == nil || b.Checkpoints == nil || b.Runtime == nil {
		return out, nil
	}
	pathSubject, unusable, ok := writeRootAskSubject(in)
	if !ok {
		return unusable, nil
	}
	defer func() {
		if err == nil && out.Authorized && out.ValidatedSubject == nil {
			subject := pathSubject
			out.ValidatedSubject = &subject
		}
	}()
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
	subject := confine.ClassifyBlockedWrite(proposed)
	// The invocation's own scratch is already inside its boundary.
	ownScratch := confine.WithinSessionDirectory(proposed, in.SessionScratchRoot)
	if subject.Kind == confine.WriteSubjectOrdinary && !ownScratch {
		// A root granted here must also pass the boundary's granted lane.
		if refused, _ := confine.GrantedWriteRootRefused(proposed); refused {
			return command.SandboxWriteRootResult{
				Denied:            true,
				DenialCause:       isolation.PathDenialControlPlanePolicy,
				ProposedWriteRoot: proposed,
			}, nil
		}
	}
	invokingSessionID, rootSessionID, err := askSessionIDs(ctx, b.Store, in.SessionID, in.ParentSessionID)
	if err != nil {
		return command.SandboxWriteRootResult{}, err
	}
	projectDir := strings.TrimSpace(in.ProjectDir)
	// What the person protects counts before any folder the call may use.
	call := hitl.ActionScope{
		ProjectID: in.ProjectID, ProjectDir: projectDir, Folders: in.Folders, SessionID: invokingSessionID, RootSessionID: rootSessionID,
		SessionScratchRoot: in.SessionScratchRoot, SessionOutputRoot: in.SessionOutputRoot,
	}
	rules := b.pathRules(ctx, call, proposed)
	userRules, approvalMatches := askedRules(rules, proposed)
	if len(rules) > 0 && rules[0].Effect == settings.ApprovalEffectDeny {
		b.recordRuleDeny(ctx, invokingSessionID, in.ProjectDir, "write_root", map[string]any{"proposed_write_root": proposed}, approvalMatches)
		return command.SandboxWriteRootResult{
			Denied:            true,
			DenialCause:       isolation.PathDenialApprovalRule,
			DeniedRules:       approvalMatches,
			ProposedWriteRoot: proposed,
		}, nil
	}
	var location *sensitivepath.Match
	if b.Locations != nil {
		if m, ok := b.Locations.ClassifyResolved(proposed, sensitivepath.ModeWrite); ok {
			location = &m
		}
	}
	// guarded paths need an answer that was given for them, not for a wider folder.
	guarded := len(userRules) > 0 || location != nil && location.Protected
	if ownScratch && !guarded {
		return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
	}
	roots := []string{}
	if projectDir != "" {
		roots = []string{projectDir}
	}
	grants := b.Runtime.SessionWriteRoots(rootSessionID, in.ProjectID)
	writeRoots, err := confine.WriteRootsForBoundary(roots, grants, in.SessionScratchRoot)
	if err != nil {
		return out, err
	}
	inRoots := confine.PathWithinRoots(proposed, writeRoots)
	answers := func(granted pathgrant.Path) bool {
		return !guarded || b.answersGuard(ctx, call, granted, approvalMatches, location)
	}
	if covering, ok := b.coveringWriteGrant(rootSessionID, in.ProjectID, proposed, subject.Kind, grants, answers); ok {
		return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: covering}, nil
	}
	if subject.Kind == confine.WriteSubjectOrdinary && inRoots && !guarded {
		return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
	}
	// The call's other folders are open to it unless the person protects the path.
	if subject.Kind == confine.WriteSubjectOrdinary && !guarded {
		own, err := confine.WriteRootsForBoundary(in.ControlPlaneScope.Roots, nil, "")
		if err != nil {
			return out, err
		}
		if confine.PathWithinRoots(proposed, own) {
			return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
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
		if createErr != nil {
			if in.CreateDirectory {
				return out, createErr
			}
			// Only refuse early when the host itself is asked to create the
			// directory; otherwise still ask without host-side creations.
			pathSubject.Create = nil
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
	if location != nil {
		target.Sensitive = true
		target.CatalogID = location.ID
		target.CatalogTitle = location.Title
		target.ProtectedSubject = target.ProtectedSubject || location.Protected
	}
	facts := gate.Facts{
		Stage: gate.StagePreSpawn,
		Ran: gate.ProducerContainment | gate.ProducerDetection | gate.ProducerConsent |
			gate.ProducerFilePath | gate.ProducerLease | gate.ProducerRule,
		File: target, UserRules: userRules,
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
			grant := autoPathChatGrant(hitl.ProposedAction{
				Scope: hitl.ActionScope{
					ProjectID:     in.ProjectID,
					ProjectDir:    projectDir,
					SessionID:     invokingSessionID,
					RootSessionID: rootSessionID,
				},
			}, proposed, pathgrant.AccessWrite, subject.Kind == confine.WriteSubjectOrdinary)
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

// writeRootAskSubject builds the reviewed subject. ok is false when the
// request names no usable path; the result then refuses a path past the
// length limit and otherwise leaves the request unauthorized.
func writeRootAskSubject(in command.SandboxWriteRootAsk) (pathgrant.Subject, command.SandboxWriteRootResult, bool) {
	if in.Subject != nil {
		return *in.Subject, command.SandboxWriteRootResult{}, true
	}
	var subject pathgrant.Subject
	var err error
	if in.AfterRefusal {
		subject, err = pathgrant.BoundaryRefusalSubject(in.ProposedWriteRoot, pathgrant.AccessWrite, in.CreateDirectory)
	} else {
		raw := in.ProposedWriteRoot
		if in.CreateDirectory && !strings.HasSuffix(raw, "/") {
			raw += "/"
		}
		subject, err = pathgrant.CapabilityRequestSubject(raw, pathgrant.AccessWrite)
	}
	switch {
	case pathgrant.IsPathTooLong(err):
		return pathgrant.Subject{}, command.SandboxWriteRootResult{
			Denied:            true,
			DenialCause:       isolation.PathDenialPathTooLong,
			ProposedWriteRoot: in.ProposedWriteRoot,
		}, false
	case err != nil:
		return pathgrant.Subject{}, command.SandboxWriteRootResult{}, false
	}
	return subject, command.SandboxWriteRootResult{}, true
}

// coveringWriteGrant returns a granted path that already covers proposed and
// answers what the person protects there.
// A protected subject needs a grant that names protected authority; ordinary
// paths may also use a covering chat write root.
func (b *WriteRootCheckpointBroker) coveringWriteGrant(rootSessionID, projectID, proposed string, kind confine.WriteSubjectKind, chatRoots []string, answers func(granted pathgrant.Path) bool) (string, bool) {
	for _, g := range b.gatePathGrants(rootSessionID, projectID) {
		if !pathgrant.CoversCanonicalTarget(g, proposed, pathgrant.AccessWrite) || !answers(g) {
			continue
		}
		if kind != confine.WriteSubjectOrdinary && confine.ClassifyBlockedWrite(pathgrant.Canonical(g.Path)).Kind == confine.WriteSubjectOrdinary {
			continue
		}
		return g.Path, true
	}
	if kind != confine.WriteSubjectOrdinary {
		return "", false
	}
	for _, root := range chatRoots {
		granted := pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true}
		if pathgrant.CoversCanonicalTarget(granted, proposed, pathgrant.AccessWrite) && answers(granted) {
			return root, true
		}
	}
	return "", false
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
	if !in.AfterRefusal {
		defer b.trackActiveAsk(invokingSessionID, reviewKey)()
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
	out := command.SandboxWriteRootResult{
		Raised:             resolved.Raised,
		Authorized:         resolved.Authorized,
		Denied:             resolved.Denied,
		DenialCause:        cause,
		ApprovalResolvedBy: resolved.ResolvedBy,
		ProposedWriteRoot:  proposed,
		UserGuidance:       resolved.UserGuidance,
	}
	if resolved.Authorized {
		out.Access = &pathgrant.Path{Path: proposed, Access: pathgrant.AccessWrite, Tree: pathSubject.Folder || in.CreateDirectory}
	}
	return out, nil
}

func (b *WriteRootCheckpointBroker) buildWriteRootCard(
	in command.SandboxWriteRootAsk,
	invokingSessionID, rootSessionID, projectDir string,
	pathSubject pathgrant.Subject,
	_ confine.WriteSubject,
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
	var quietOptions []hitl.ApprovalOption
	if !in.CreateDirectory && len(creations) == 0 {
		quietOptions = hitl.QuietOptions(grantAction, decision, nil, func(key string) bool {
			if b.Authority == nil {
				return false
			}
			_, live := b.Authority.AskQuietLive(grantAction.Scope.ChatSession(), key)
			return live
		})
	}
	plan, err := hitl.PathAccessPlan(
		[]pathgrant.Subject{pathSubject},
		grantAction,
		hitl.WithPathDecision(decision),
		hitl.WithPathPresentation(toolName, summary, band, code, approvalMatches),
		hitl.WithPathCreations(pathSubject.Path, creations),
		hitl.WithPathQuietOptions(quietOptions),
		hitl.WithPathAfterRefusal(in.AfterRefusal),
	)
	if err != nil {
		return sandboxAskCard{}, toolrejection.ApprovalPlanInvalid()
	}
	return sandboxAskCard{
		Action: grantAction, Title: plan.Subject.Title, Plan: plan,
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
		BlockReason: policycode.ApprovalRuleDenied.String(), RejectCode: policycode.ApprovalRuleDenied.String(),
		ApprovalRules: citations,
	})
}

func resolvedUserGuidance(final *hitl.CheckpointResponse) string {
	if final == nil || final.Result == nil || final.Status != api.CheckpointStatusRejected || final.ResolvedBy != authzledger.ResolvedByHuman {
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
	_, rootSessionID, err := askSessionIDs(ctx, b.Store, sessionID, parentSessionID)
	if err != nil {
		return nil
	}
	return b.Runtime.SessionWriteRoots(rootSessionID, b.sessionProjectID(ctx, rootSessionID))
}

// projectRoots is the write-jail root set a write-root card is reviewed under.
func projectRoots(projectDir string) []string {
	if strings.TrimSpace(projectDir) == "" {
		return nil
	}
	return []string{projectDir}
}

func autoPathChatGrant(action hitl.ProposedAction, path string, access pathgrant.Access, tree bool) hitl.ApprovalGrant {
	path = pathgrant.Canonical(path)
	shape := "exact"
	if tree {
		shape = "tree"
	}
	raw := strings.Join([]string{
		string(hitl.ApprovalGrantScopeChat), string(hitl.ApprovalGrantCategoryPath),
		path, string(access), shape, action.Scope.ChatSession(),
	}, "\x00")
	sum := sha256.Sum256([]byte(raw))
	return hitl.ApprovalGrant{
		ID:    "grant_" + hex.EncodeToString(sum[:8]),
		Scope: hitl.ApprovalGrantScopeChat,
		Predicate: hitl.ApprovalGrantPredicate{
			Category: hitl.ApprovalGrantCategoryPath,
			Pattern:  path,
			Path:     &pathgrant.Path{Path: path, Access: access, Tree: tree},
		},
		ChatSessionID: action.Scope.ChatSession(),
		ProjectID:     action.Scope.ProjectID,
		ProjectDir:    action.Scope.ProjectDir,
		Title:         hitl.TitleAllowForThisChat,
		Coverage:      path,
		GrantedAt:     time.Now().UTC(),
		ExpiresWhen:   hitl.ExpiresWhenChatDeleted,
		ReaskWhen:     hitl.ReaskWhenDifferentPath,
		Source:        "auto",
	}
}
