package session

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"slices"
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
	// Rule returns the rule for a proposed path, given the attached folders.
	Rule func(ctx context.Context, projectID, projectDir, proposed string, roots []string) (settings.ApprovalRule, bool)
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
	writeRoots, err := confine.WriteRootsForBoundary(roots, grants, in.SessionScratchRoot)
	if err != nil {
		return out, err
	}
	inRoots := confine.PathWithinRoots(proposed, writeRoots)
	var rule settings.ApprovalRule
	matched := false
	if b.Rule != nil {
		rule, matched = b.Rule(ctx, in.ProjectID, projectDir, proposed, in.Roots)
	}
	if matched && b.ruleHoldsInFolder(in, rule, pathSubject) {
		if rule.Effect == settings.ApprovalEffectAsk {
			if b.hasFileGrant(rootSessionID, in.ProjectID, proposed) {
				return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
			}
			pathSubject = pathSubject.OnlyThis()
			pathSubject.Folder = in.CreateDirectory
		}
	} else {
		if covering, ok := b.coveringWriteGrant(rootSessionID, in.ProjectID, proposed, subject.Kind, grants); ok {
			return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: covering}, nil
		}
		if subject.Kind == confine.WriteSubjectOrdinary && inRoots {
			return command.SandboxWriteRootResult{Authorized: true, ProposedWriteRoot: proposed}, nil
		}
	}
	var userRule *gate.UserRule
	var approvalMatches []hitl.ApprovalRuleMatch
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
			grant := autoPathChatGrant(hitl.ProposedAction{
				Scope: hitl.ActionScope{
					ProjectID:     in.ProjectID,
					ProjectDir:    projectDir,
					SessionID:     invokingSessionID,
					RootSessionID: rootSessionID,
				},
			}, proposed, pathgrant.AccessWrite, subject.Kind == confine.WriteSubjectOrdinary && !pathSubject.Alone)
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

// ruleHoldsInFolder reports whether rule keeps programs from writing the path
// although it lies in an attached folder. Asking for a whole folder opens it as
// before; the rule still holds each file inside.
func (b *WriteRootCheckpointBroker) ruleHoldsInFolder(in command.SandboxWriteRootAsk, rule settings.ApprovalRule, subject pathgrant.Subject) bool {
	if !confine.PathWithinRoots(subject.Path, in.Roots) {
		return false
	}
	if rule.Effect == settings.ApprovalEffectDeny {
		return true
	}
	if b.ApprovalsDisabled != nil && b.ApprovalsDisabled(strings.TrimSpace(in.ProjectDir)) {
		return false
	}
	return rule.Effect == settings.ApprovalEffectAsk && (!subject.Folder || in.AfterRefusal || len(subject.Create) > 0)
}

// hasFileGrant reports a live approval for writing exactly this path.
func (b *WriteRootCheckpointBroker) hasFileGrant(rootSessionID, projectID, path string) bool {
	return slices.ContainsFunc(b.gatePathGrants(rootSessionID, projectID), func(grant pathgrant.Path) bool {
		return grant.Access == pathgrant.AccessWrite && !grant.Tree && confine.PathEqual(grant.Path, path)
	})
}

// coveringWriteGrant returns the granted path that already covers proposed.
// A protected subject needs a grant that names protected authority; ordinary
// paths may also use a covering chat write root.
func (b *WriteRootCheckpointBroker) coveringWriteGrant(rootSessionID, projectID, proposed string, kind confine.WriteSubjectKind, chatRoots []string) (string, bool) {
	for _, g := range b.gatePathGrants(rootSessionID, projectID) {
		if !pathgrant.CoversCanonicalTarget(g, proposed, pathgrant.AccessWrite) {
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
		if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: root, Access: pathgrant.AccessWrite, Tree: true}, proposed, pathgrant.AccessWrite) {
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
