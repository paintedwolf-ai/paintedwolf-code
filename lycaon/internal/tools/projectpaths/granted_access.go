package projectpaths

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/tools"
)

// GrantedAccessSource resolves project-scoped path authority.
type GrantedAccessSource func(rootSessionID, projectID, abs string, write bool) (Access, bool)

// Access is the approved filesystem subject a grant installed.
type Access struct {
	Path string
	Tree bool
}

type accessRegistration struct {
	source GrantedAccessSource
}

var (
	grantedAccessMu sync.RWMutex
	grantedAccess   *accessRegistration
)

// SetGrantedAccessSource installs path authority and returns its owner's release.
func SetGrantedAccessSource(fn GrantedAccessSource) func() {
	registration := &accessRegistration{source: fn}
	grantedAccessMu.Lock()
	grantedAccess = registration
	grantedAccessMu.Unlock()
	return func() {
		grantedAccessMu.Lock()
		defer grantedAccessMu.Unlock()
		if grantedAccess == registration {
			grantedAccess = nil
		}
		registration.source = nil
	}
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
	rootSession := strings.TrimSpace(tctx.Identity.ParentSessionID)
	if rootSession == "" {
		rootSession = strings.TrimSpace(tctx.Identity.SessionID)
	}
	access, ok := lookupGrantedAccess(tctx, rootSession, abs, op != sandbox.PathOpRead)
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
	scopeRel, err := filepath.Rel(anchor, abs)
	if err != nil || scopeRel == ".." || strings.HasPrefix(scopeRel, ".."+string(filepath.Separator)) {
		return Resolved{}, false
	}
	if scopeRel == "." {
		scopeRel = ""
	}
	return Resolved{
		Abs:         abs,
		DisplayPath: abs,
		ScopeRel:    filepath.ToSlash(scopeRel),
		Root:        projectroot.RootRef{Path: anchor, External: true},
		External:    true,
	}, true
}

func lookupGrantedAccess(tctx tools.ToolContext, rootSession, abs string, write bool) (Access, bool) {
	accesses := append([]hitl.GrantedPathDelta(nil), tctx.Files.ApprovedFileAccess...)
	if tctx.Files.FileChangeReview != nil {
		accesses = append(accesses, tctx.Files.PreparedFileAccess...)
	}
	reqAccess := pathgrant.AccessRead
	if write {
		reqAccess = pathgrant.AccessWrite
	}
	for _, access := range accesses {
		grantAccess := pathgrant.AccessRead
		if access.Write {
			grantAccess = pathgrant.AccessWrite
		}
		if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: access.Path, Access: grantAccess, Tree: access.Tree}, abs, reqAccess) {
			return Access{Path: pathgrant.Canonical(access.Path), Tree: access.Tree}, true
		}
	}
	grantedAccessMu.RLock()
	var source GrantedAccessSource
	if grantedAccess != nil {
		source = grantedAccess.source
	}
	grantedAccessMu.RUnlock()
	if source != nil {
		return source(rootSession, tctx.Identity.ProjectID, abs, write)
	}
	return Access{}, false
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
		grantAccess := pathgrant.AccessRead
		if access.Write {
			grantAccess = pathgrant.AccessWrite
		}
		if pathgrant.CoversCanonicalTarget(pathgrant.Path{Path: access.Path, Access: grantAccess, Tree: access.Tree}, abs, pathgrant.AccessWrite) {
			prepared = true
			break
		}
	}
	if !prepared {
		return false
	}
	rootSession := strings.TrimSpace(tctx.Identity.ParentSessionID)
	if rootSession == "" {
		rootSession = strings.TrimSpace(tctx.Identity.SessionID)
	}
	tctx.Files.FileChangeReview = nil
	_, held := lookupGrantedAccess(tctx, rootSession, abs, true)
	return !held
}
