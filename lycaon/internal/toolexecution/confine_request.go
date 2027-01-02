package toolexecution

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/tools"
)

// PathPreflightResult is the structured outcome of a write-root or read-path preflight.
type PathPreflightResult struct {
	Authorized  bool
	DenialCause isolation.PathDenialCause
	// ApprovalResolvedBy names who ended a rejected approval no person decided.
	ApprovalResolvedBy string
	DeniedRules        []hitl.ApprovalRuleMatch
	UserGuidance       string
	ControlPlanePermit *confine.ControlPlanePermit
	// ValidatedSubject carries the canonical path and folder/file shape resolved
	// during preflight so recording never re-stats after review.
	ValidatedSubject *pathgrant.Subject
	// FileAccess is exact authority the review approved for this call only.
	FileAccess []pathgrant.Path
}

// SessionWriteRootOverlay returns the session tree’s approved write paths.
type SessionWriteRootOverlay func(ctx context.Context, sessionID, parentSessionID string) []string

// WriteRootPreflight resolves one explicit root before process spawn.
type WriteRootPreflight func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, root string) (PathPreflightResult, error)

func (e *Boundary) SetWriteRootPreflight(fn WriteRootPreflight) {
	if e != nil {
		e.writeRootPreflight = fn
	}
}

// ReadPathPreflight resolves one explicit protected read path before spawn.
type ReadPathPreflight func(ctx context.Context, tool string, args map[string]any, tc tools.ToolContext, path string) (PathPreflightResult, error)

func (e *Boundary) SetReadPathPreflight(fn ReadPathPreflight) {
	if e != nil {
		e.readPathPreflight = fn
	}
}

// SessionReadPathOverlay returns the session tree's live protected-read leases.
type SessionReadPathOverlay func(ctx context.Context, sessionID, parentSessionID string) []string

// SetSessionReadPathOverlay supplies read grants to review and execution.
func (e *Boundary) SetSessionReadPathOverlay(fn SessionReadPathOverlay) {
	if e != nil {
		e.sessionReadOverlay = fn
	}
}

// SetSessionWriteRootOverlay supplies write grants to review and execution.
func (e *Boundary) SetSessionWriteRootOverlay(fn SessionWriteRootOverlay) {
	if e != nil {
		e.sessionOverlay = fn
	}
}

// SessionListenGrant reports the session tree's live local-listener lease.

// SessionLoopbackGrant reports chat authority for outbound local connections.

// SetSessionListenGrant supplies chat listener authority to confined spawns.
func (e *Boundary) SetSessionListenGrant(fn tools.SessionListenGrant) {
	if e != nil {
		e.sessionListenGrant = fn
	}
}

// SetSessionLoopbackGrant wires the chat's local client lease source.
func (e *Boundary) SetSessionLoopbackGrant(fn tools.SessionLoopbackGrant) {
	if e != nil {
		e.sessionLoopbackGrant = fn
	}
}

// Copy live listener authority before constructing the spawn boundary.
func (e *Boundary) applySessionListenGrant(ctx context.Context, tctx *tools.ToolContext) {
	if e == nil || e.sessionListenGrant == nil || tctx == nil || tctx.Files.PackageExecution != nil {
		return
	}
	granted, ports := e.sessionListenGrant(ctx, tctx.Identity.SessionID, tctx.Identity.ParentSessionID)
	if !granted {
		return
	}
	tctx.Local.LocalListenGranted = true
	tctx.Local.LocalListenPorts = ports
}

func (e *Boundary) applySessionLoopbackGrant(ctx context.Context, tctx *tools.ToolContext) {
	if e == nil || e.sessionLoopbackGrant == nil || tctx == nil || tctx.Files.PackageExecution != nil {
		return
	}
	granted, ports := e.sessionLoopbackGrant(ctx, tctx.Identity.SessionID, tctx.Identity.ParentSessionID)
	if !granted {
		return
	}
	tctx.Local.LoopbackConnectGranted = true
	tctx.Local.LoopbackConnectPorts = ports
}

func (e *Boundary) overlayWriteRoots(ctx context.Context, tctx tools.ToolContext) []string {
	var roots []string
	if planned, ok := ctx.Value(capabilityReviewRootsKey{}).([]string); ok {
		roots = append(roots, planned...)
	}
	if e != nil && e.sessionOverlay != nil {
		roots = append(roots, e.sessionOverlay(ctx, tctx.Identity.SessionID, tctx.Identity.ParentSessionID)...)
	}
	roots = append(roots, tctx.Host.RealizationWriteRoots...)
	return tools.UniqueRoots(roots)
}

// standingWriteRoots returns the write roots supplied by prior-call standing
// grants (sessionOverlay and durable PathGrants) or reviewed parent overlays.
// They remain in GrantedWriteRoots for sandbox authority, but never select a
// folder for observation without an explicit current-action target.
func (e *Boundary) standingWriteRoots(ctx context.Context, tctx tools.ToolContext) []string {
	var roots []string
	if planned, ok := ctx.Value(capabilityReviewRootsKey{}).([]string); ok {
		roots = append(roots, planned...)
	}
	if e != nil && e.sessionOverlay != nil {
		roots = append(roots, e.sessionOverlay(ctx, tctx.Identity.SessionID, tctx.Identity.ParentSessionID)...)
	}
	for _, grant := range tctx.Files.PathGrants {
		if grant.Access.Permits(pathgrant.AccessWrite) && strings.TrimSpace(grant.Path) != "" {
			roots = append(roots, grant.Path)
		}
	}
	return tools.UniqueRoots(roots)
}

// PathGrantsSource returns active path grants for a chat session and project.
type PathGrantsSource func(session, project string) []pathgrant.Path

// SetPathGrantsSource supplies unified path grants to review and execution.
func (e *Boundary) SetPathGrantsSource(fn PathGrantsSource) {
	if e != nil {
		e.pathGrantsSource = fn
	}
}

// PathRulesSource returns the path rules that hold for a call's programs.
type PathRulesSource func(ctx context.Context, scope hitl.ActionScope) []pathrule.Rule

// SetPathRulesSource supplies path rules to review and execution.
func (e *Boundary) SetPathRulesSource(fn PathRulesSource) {
	if e != nil {
		e.pathRulesSource = fn
	}
}

// PersonalPlacesSource returns the person's own folders that are closed to a
// call's programs.
type PersonalPlacesSource func(ctx context.Context, scope hitl.ActionScope) []string

// SetPersonalPlacesSource supplies the closed folders to review and execution.
func (e *Boundary) SetPersonalPlacesSource(fn PersonalPlacesSource) {
	if e != nil {
		e.personalPlacesSource = fn
	}
}

// readPathRules carries the path rules that hold now into tc, and the reading of
// the closed folders, which judges each of them and only a program's boundary needs.
func (e *Boundary) readPathRules(ctx context.Context, tc *tools.ToolContext) {
	if e == nil {
		return
	}
	var rules []pathrule.Rule
	if e.pathRulesSource != nil {
		rules = e.pathRulesSource(ctx, tc.ApprovalScope())
	}
	tc.Files.PathRules = append(rules, tc.Files.ChangeRule.ClosedFolders(*tc)...)
	if e.personalPlacesSource != nil {
		ctx, scope, roots := context.WithoutCancel(ctx), tc.ApprovalScope(), tc.Source.Roots
		tc.Files.PersonalPlaces = confine.ReadPersonalPlaces(func() (closed, repositories []string) {
			if closed = e.personalPlacesSource(ctx, scope); len(closed) > 0 {
				repositories = attachedRepositories(roots)
			}
			return closed, repositories
		})
	}
}

// attachedRepositories is the Git data of the attached folders: the folder's
// repository entry and, for a linked worktree, the common directory. Git reads
// both for any use of the folder, and either can lie outside it. A pointer
// counts only when the directory it names records the worktree in turn, so a
// project cannot open a folder by naming it.
func attachedRepositories(roots []projectroot.RootRef) []string {
	var data []string
	for _, root := range roots {
		repo, err := gitrepo.Discover(root.Path)
		if err != nil || repo.Root == "" {
			continue
		}
		entry := filepath.Join(repo.Root, ".git")
		if _, common, linked := privategit.LinkedWorktreeGitDirs(repo.Root); linked {
			data = append(data, entry, common)
		} else if info, err := os.Lstat(entry); err == nil && info.IsDir() {
			data = append(data, entry)
		}
	}
	return data
}

func (e *Boundary) pathGrants(tctx tools.ToolContext) []pathgrant.Path {
	if e == nil || e.pathGrantsSource == nil {
		return nil
	}
	return e.pathGrantsSource(tctx.ChatSessionID(), strings.TrimSpace(tctx.Identity.ProjectID))
}

// readPathGrants carries the path grants that hold now into tc, and which of
// them a person gave. A grant that a policy gave lets a program use the path
// but answers no question about the program.
func (e *Boundary) readPathGrants(tc *tools.ToolContext) {
	if e == nil || e.pathGrantsSource == nil {
		return
	}
	tc.Files.PathGrants = e.pathGrants(*tc)
	tc.Files.AnsweredPaths = nil
	if e.Approvals == nil || e.Approvals.approvalGate == nil {
		return
	}
	project, chat := strings.TrimSpace(tc.Identity.ProjectID), tc.ChatSessionID()
	for _, grant := range e.Approvals.approvalGate.ListGrants(chat) {
		if grant.Predicate.Category != hitl.ApprovalGrantCategoryPath || grant.Predicate.Path == nil ||
			grant.GrantedByPersonID == "" || grant.GrantedByPolicy != nil {
			continue
		}
		inChat := chat != "" && grant.ChatSessionID == chat
		if grant.Scope == hitl.ApprovalGrantScopeChat && inChat && (project == "" || grant.ProjectID == "" || grant.ProjectID == project) || grant.AppliesInProject(project) {
			tc.Files.AnsweredPaths = append(tc.Files.AnsweredPaths, *grant.Predicate.Path)
		}
	}
}

// ActionConfineInputsForContext maps an invocation context onto the one
// per-action confine construction input (hitl.ActionConfineRequest).

// actionConfineRequest is the executor's gate-side view of the request the
// spawn path will apply for this action.
func (e *Boundary) actionConfineRequest(ctx context.Context, tctx tools.ToolContext) confine.Request {
	if e != nil && e.pathGrantsSource != nil {
		tctx.Files.PathGrants = e.pathGrants(tctx)
	}
	e.readPathRules(ctx, &tctx)
	return hitl.ActionConfineRequest(tools.ActionConfineInputsForContext(tctx, e.overlayWriteRoots(ctx, tctx)))
}

// SandboxRoots lists what the boundary a process of this call would get opens.
func (e *Boundary) SandboxRoots(ctx context.Context, tc tools.ToolContext) ([]confine.SandboxRoot, bool) {
	return confine.SandboxRoots(e.actionConfineRequest(ctx, tc))
}
