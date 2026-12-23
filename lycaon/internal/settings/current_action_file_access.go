package settings

import (
	"path/filepath"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

func (g *RuleApprovalGate) currentActionFileAccess(action hitl.ProposedAction) []pathgrant.Path {
	var access []pathgrant.Path
	for _, target := range g.declaredFileTargets(action) {
		// Relative escapes remain invalid tool arguments, not grant subjects.
		if !target.OutsideRoots || !filepath.IsAbs(target.Path) {
			continue
		}
		mode := pathgrant.AccessRead
		if target.Mode == gate.ModeWrite {
			mode = pathgrant.AccessWrite
		}
		access = append(access, pathgrant.Path{
			Path: pathgrant.Canonical(target.Path), Access: mode,
		})
	}
	return access
}

// Current-action authority covers the same exact directional subject during
// prepared effect review, without becoming a reusable grant or covering other gates.
func currentActionCoversTarget(action hitl.ProposedAction, target *gate.FileTarget) bool {
	canonicalTarget := pathgrant.Canonical(target.Path)
	if canonicalTarget == "" {
		return false
	}
	want := pathgrant.AccessRead
	if target.Mode == gate.ModeWrite {
		want = pathgrant.AccessWrite
	}
	for _, access := range action.Invocation.ApprovedFileAccess {
		if access.Tree {
			continue
		}
		if pathgrant.CoversCanonicalTarget(pathgrant.Path{
			Path:   access.Path,
			Access: access.Access,
			Tree:   false,
		}, canonicalTarget, want) {
			return true
		}
	}
	return false
}

// pathAuthorityCoversTarget reports whether this call's approval or a standing
// grant covers the target. The folder a call named as its destination covers an
// ordinary file created directly inside it; a sensitive or protected file needs
// authority for its own path.
func (g *RuleApprovalGate) pathAuthorityCoversTarget(durable []ApprovalGrant, action hitl.ProposedAction, target *gate.FileTarget) bool {
	if currentActionCoversTarget(action, target) || grantedPathCoversTarget(g, durable, action, target) {
		return true
	}
	if target.Folder == "" || target.Sensitive || target.ProtectedSubject ||
		pathgrant.Canonical(filepath.Dir(target.Path)) != pathgrant.Canonical(target.Folder) {
		return false
	}
	folder := &gate.FileTarget{Path: target.Folder, Mode: target.Mode}
	return currentActionCoversTarget(action, folder) || grantedPathCoversTarget(g, durable, action, folder)
}

func (g *RuleApprovalGate) fileAccessCoversTargets(durable []ApprovalGrant, action hitl.ProposedAction) bool {
	targets := g.declaredFileTargets(action)
	if len(targets) == 0 {
		return false
	}
	for _, target := range targets {
		if !g.pathAuthorityCoversTarget(durable, action, target) {
			return false
		}
	}
	return true
}
