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
			Path: pathgrant.Canonical(target.Path), Access: mode, Tree: mode == pathgrant.AccessRead && readsFolder(action, target),
		})
	}
	return access
}

// readsFolder reports a folder on the card. Its answer opens what is in it, as
// the card says and as an answer that lasts longer does.
func readsFolder(action hitl.ProposedAction, target *gate.FileTarget) bool {
	subject, err := pathgrant.FileToolSubject(action.Invocation.Tool, target.Path, pathgrant.AccessRead, target.Exists)
	return err == nil && subject.Folder
}

// Current-action authority covers the same exact directional subject during
// prepared effect review, without becoming a reusable grant or covering other gates.
// A folder approved for reading also covers what is in it, as folderOpens says.
func (g *RuleApprovalGate) currentActionCoversTarget(action hitl.ProposedAction, target *gate.FileTarget) bool {
	canonicalTarget := pathgrant.Canonical(target.Path)
	if canonicalTarget == "" {
		return false
	}
	want := pathgrant.AccessRead
	if target.Mode == gate.ModeWrite {
		want = pathgrant.AccessWrite
	}
	for _, access := range action.Invocation.ApprovedFileAccess {
		if access.Tree && access.Access != pathgrant.AccessRead {
			continue
		}
		access.Tree = access.Tree && (!target.Sensitive && !target.ProtectedSubject || g.folderOpens(access.Path, canonicalTarget))
		if pathgrant.CoversCanonicalTarget(access, canonicalTarget, want) {
			return true
		}
	}
	return false
}

// pathAuthorityCoversTarget reports whether this call's approval or a standing
// grant covers the target. Authority for a folder the call named as its
// destination holds for the ordinary files the call creates in it. A sensitive or
// protected file needs authority for its own path.
func (g *RuleApprovalGate) pathAuthorityCoversTarget(durable []ApprovalGrant, action hitl.ProposedAction, target *gate.FileTarget) bool {
	covered := func(target *gate.FileTarget) bool {
		return g.currentActionCoversTarget(action, target) || grantedPathCoversTarget(g, durable, action, target)
	}
	if covered(target) {
		return true
	}
	if target.Mode != gate.ModeWrite || target.Sensitive || target.ProtectedSubject {
		return false
	}
	folder, ok := action.Invocation.CallFolderFor(target.Path)
	return ok && covered(&gate.FileTarget{Path: folder, Mode: target.Mode})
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
