package projectpaths

import (
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
)

// Access is the approved filesystem subject a grant installed.
type Access struct {
	Path string
	Tree bool
}

// resolveGranted anchors scope on the approved path.
func resolveGranted(tctx tools.ToolContext, modelPath string, op sandbox.PathOp) (Resolved, bool) {
	abs := modelPath
	if abs == "" || !filepath.IsAbs(abs) {
		// Grants apply only to absolute paths.
		return Resolved{}, false
	}
	// Canonical paths keep aliases within the granted tree.
	abs = pathgrant.Canonical(abs)
	if abs == "" {
		return Resolved{}, false
	}
	access, ok := lookupGrantedAccess(tctx, abs, op != sandbox.PathOpRead)
	if !ok {
		return Resolved{}, false
	}
	anchor := pathgrant.Canonical(access.Path)
	if anchor == "" {
		return Resolved{}, false
	}
	if !access.Tree {
		// Missing parents need an existing effect anchor; authority stays on the leaf.
		anchor = existingEffectAnchor(filepath.Dir(anchor))
	}
	scopeRel, ok := relativeUnderAnchor(anchor, abs)
	if !ok {
		return Resolved{}, false
	}
	return Resolved{
		Abs:         abs,
		DisplayPath: abs,
		ScopeRel:    scopeRel,
		Root:        projectroot.RootRef{Path: anchor, External: true},
		External:    true,
	}, true
}

// resolveBeyondLink gives the file outside the attached folders that a link in
// them leads to, where a grant opens it. A worker's links stay in its branch.
func resolveBeyondLink(tctx tools.ToolContext, abs string, op sandbox.PathOp) (Resolved, bool, error) {
	if tctx.Source.WorkerBranchRoot != "" {
		return Resolved{}, false, nil
	}
	reached := pathgrant.LeadsOutside(abs, workspaceRoots(tctx), op != sandbox.PathOpRead)
	if reached == "" {
		return Resolved{}, false, nil
	}
	if reject := controlPlaneReject(tctx, reached, op); reject != nil {
		return Resolved{}, false, reject
	}
	granted, ok := resolveGranted(tctx, reached, op)
	return granted, ok, nil
}

func relativeUnderAnchor(anchor, abs string) (string, bool) {
	if scopeRel, err := filepath.Rel(anchor, abs); err == nil && scopeRel != ".." && !strings.HasPrefix(scopeRel, ".."+string(filepath.Separator)) {
		if scopeRel == "." {
			return "", true
		}
		return filepath.ToSlash(scopeRel), true
	}
	if !fspath.PathAtOrUnder(abs, anchor) {
		return "", false
	}
	if fspath.PathEqual(abs, anchor) {
		return "", true
	}
	cleanAnchor := filepath.Clean(anchor)
	cleanAbs := filepath.Clean(abs)
	if cleanAnchor == string(filepath.Separator) {
		return filepath.ToSlash(strings.TrimPrefix(cleanAbs, string(filepath.Separator))), true
	}
	anchorParts := strings.Split(cleanAnchor, string(filepath.Separator))
	absParts := strings.Split(cleanAbs, string(filepath.Separator))
	if len(absParts) <= len(anchorParts) {
		return "", false
	}
	return filepath.ToSlash(filepath.Join(absParts[len(anchorParts):]...)), true
}

func grantedAccessEntries(tctx tools.ToolContext, write bool) []pathgrant.Path {
	entries := append([]pathgrant.Path(nil), tctx.Files.ApprovedFileAccess...)
	if tctx.Files.FileChangeReview != nil {
		entries = append(entries, tctx.Files.PreparedFileAccess...)
	}
	if tctx.Files.PathGrantsSource != nil {
		entries = append(entries, tctx.Files.PathGrantsSource(tctx.ChatSessionID(), strings.TrimSpace(tctx.Identity.ProjectID))...)
		return entries
	}
	entries = append(entries, tctx.Files.PathGrants...)
	if !write {
		for _, root := range tctx.Files.ReadRoots {
			if canonicalRoot := pathgrant.Canonical(root); canonicalRoot != "" {
				entries = append(entries, pathgrant.Path{Path: canonicalRoot, Access: pathgrant.AccessRead, Tree: true})
			}
		}
	}
	return entries
}

func lookupGrantedAccess(tctx tools.ToolContext, abs string, write bool) (Access, bool) {
	reqAccess := pathgrant.AccessRead
	if write {
		reqAccess = pathgrant.AccessWrite
	}
	protectedTarget := targetProtectedForAccess(abs, write)
	for _, grant := range grantedAccessEntries(tctx, write) {
		if !grantPermitsTarget(grant, abs, reqAccess, protectedTarget) {
			continue
		}
		return Access{Path: pathgrant.Canonical(grant.Path), Tree: grant.Tree}, true
	}
	return Access{}, false
}

func targetProtectedForAccess(abs string, write bool) bool {
	kind := confine.ClassifyBlockedWrite(abs).Kind
	if write {
		return kind != confine.WriteSubjectOrdinary
	}
	return kind == confine.WriteSubjectKeyMaterial
}

func grantPermitsTarget(grant pathgrant.Path, abs string, reqAccess pathgrant.Access, protectedTarget bool) bool {
	if !pathgrant.CoversCanonicalTarget(grant, abs, reqAccess) {
		return false
	}
	if !protectedTarget {
		return true
	}
	// Floors stay closed under ordinary ancestor grants; only a grant naming a
	// protected path itself opens a protected target.
	return confine.ClassifyBlockedWrite(pathgrant.Canonical(grant.Path)).Kind != confine.WriteSubjectOrdinary
}

// ReliesOnPreparedAccess reports that write access to abs exists only as access
// prepared for a pending file-change review. That review authorises only the
// file changes it sees, so a change it will not see has no authority.
func ReliesOnPreparedAccess(tctx tools.ToolContext, abs string) bool {
	abs = pathgrant.Canonical(abs)
	if abs == "" {
		return false
	}
	prepared := false
	for _, access := range tctx.Files.PreparedFileAccess {
		if pathgrant.CoversCanonicalTarget(access, abs, pathgrant.AccessWrite) {
			prepared = true
			break
		}
	}
	if !prepared {
		return false
	}
	tctx.Files.FileChangeReview = nil
	_, held := lookupGrantedAccess(tctx, abs, true)
	return !held
}
