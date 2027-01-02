package confine

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// addControlPlaneReadFloor keeps directory read grants from exposing control
// data nested within the approved path. The invocation's own session scratch
// stays readable; other sessions' scratch remains behind the floor.
func addControlPlaneReadFloor(rules *FilesystemRules, c Confinement) {
	if secretReadDenyDisabled() {
		return
	}
	denied := controlPlaneReadDenyRootsResolved()
	if len(denied) == 0 {
		return
	}
	rules.add(fsRule{op: opRead, matches: subpathMatches(denied, FloorReadControlPlane)})
	allowed := append(workspaceReadAllowBacks(c), resolveEach(c.ReadRoots)...)
	allowed = append(allowed, ordinaryGrantedReadRoots(c)...)
	allowed = append(allowed, c.privateWorkRoots()...)
	addManagedReadRoots(rules, append(subpathMatches(denied, FloorReadControlPlane), readDenyMatches(c)...), allowed)
	var matches []fsMatch
	reachable := append([]string(nil), allowed...)
	for _, g := range protectedReadGrantsSurvivingControlPlane(c, denied) {
		reachable = append(reachable, g.ResolvedPath)
		if g.Subtree {
			matches = append(matches, fsMatch{subpath: g.ResolvedPath})
		} else {
			matches = append(matches, fsMatch{literal: g.ResolvedPath})
		}
	}
	rules.add(fsRule{op: opRead, allow: true, matches: matches})
	if len(reachable) == 0 {
		return
	}
	rules.add(fsRule{op: opReadMetadata, allow: true, matches: literalMatches(traversalAncestors(denied, reachable), "")})
}

// addManagedReadRoots reopens managed read roots beneath a read denial. They
// override denied ancestors only: a denial below a managed root still holds,
// and only an approved read grant lifts that.
func addManagedReadRoots(rules *FilesystemRules, denied []fsMatch, managed []string) {
	deniedPaths := make([]string, 0, len(denied))
	for _, m := range denied {
		if path := matchPath(m); path != "" {
			deniedPaths = append(deniedPaths, path)
		}
	}
	var reopened []string
	for _, root := range managed {
		if underAny(root, deniedPaths) {
			reopened = append(reopened, root)
		}
	}
	rules.add(fsRule{op: opRead, allow: true, matches: subpathMatches(reopened, "")})
	var below []fsMatch
	var belowPaths []string
	for _, m := range denied {
		if path := matchPath(m); path != "" && strictlyUnderAny(path, reopened) {
			below = append(below, m)
			belowPaths = append(belowPaths, path)
		}
	}
	rules.add(fsRule{op: opRead, matches: below})
	var inner []string
	for _, root := range reopened {
		if strictlyUnderAny(root, belowPaths) {
			inner = append(inner, root)
		}
	}
	rules.add(fsRule{op: opRead, allow: true, matches: subpathMatches(inner, "")})
}

// ordinaryGrantedReadRoots returns canonical tree read grants that lie outside
// the control-plane and key-material read floors.
func ordinaryGrantedReadRoots(c Confinement) []string {
	if len(c.GrantedPaths.ReadRoots) == 0 {
		return nil
	}
	var out []string
	for _, p := range resolveEach(c.GrantedPaths.ReadRoots) {
		if ControlPlaneReadDenied(p) || ClassifyBlockedWrite(p).Kind == WriteSubjectKeyMaterial {
			continue
		}
		out = append(out, p)
	}
	return out
}

// reopenedOrdinaryReadFiles returns canonical literal read files that reopen
// beneath configured read denials without lifting protected or control-plane floors.
func reopenedOrdinaryReadFiles(deny []fsMatch, files []string) []string {
	if len(files) == 0 || len(deny) == 0 {
		return nil
	}
	var configured, floors []string
	for _, m := range deny {
		p := matchPath(m)
		if p == "" {
			continue
		}
		if m.layer == FloorReadConfigured {
			configured = append(configured, p)
		} else {
			floors = append(floors, p)
		}
	}
	if len(configured) == 0 {
		return nil
	}
	var out []string
	for _, p := range resolveEach(files) {
		if ControlPlaneReadDenied(p) || ClassifyBlockedWrite(p).Kind == WriteSubjectKeyMaterial {
			continue
		}
		if underAny(p, configured) && !underAny(p, floors) {
			out = append(out, p)
		}
	}
	return out
}

func matchPath(m fsMatch) string {
	if m.literal != "" {
		return m.literal
	}
	return m.subpath
}

func strictlyUnderAny(path string, ancestors []string) bool {
	for _, ancestor := range ancestors {
		if path != ancestor && fspath.PathAtOrUnder(path, ancestor) {
			return true
		}
	}
	return false
}

// workspaceReadAllowBacks lists the managed workspaces an invocation may read.
// A root the invocation excludes loses its carve-out, so its own read roots
// are all that remains readable inside.
func workspaceReadAllowBacks(c Confinement) []string {
	excluded := resolveEach(c.ReadDenyPaths)
	var out []string
	for _, root := range SecretReadAllowBackRoots() {
		if !underAny(root, excluded) {
			out = append(out, root)
		}
	}
	return out
}

// protectedReadGrantsSurvivingControlPlane returns approved protected read
// grants that survive addControlPlaneReadFloor: grants disjoint from the state
// tree (which addManagedReadRoots would otherwise re-deny beneath wider ordinary
// read roots like home) and grants inside an excluded workspace allow-back.
// Grants inside the state tree or spanning over it never override the
// control-plane floor.
func protectedReadGrantsSurvivingControlPlane(c Confinement, denied []string) []ProtectedPathGrant {
	excluded := resolveEach(c.ReadDenyPaths)
	var out []ProtectedPathGrant
	for _, g := range c.ProtectedReadGrants {
		if underAny(g.ResolvedPath, denied) && !(underSecretReadAllowBack(g.ResolvedPath) && underAny(g.ResolvedPath, excluded)) {
			continue
		}
		if g.Subtree && anyStrictlyUnder(denied, g.ResolvedPath) {
			continue
		}
		out = append(out, g)
	}
	return out
}

func anyStrictlyUnder(paths []string, ancestor string) bool {
	for _, p := range paths {
		if fspath.PathAtOrUnder(p, ancestor) && !fspath.PathEqual(p, ancestor) {
			return true
		}
	}
	return false
}

// WorkerReadDenyRoots lists the managed workspaces a worker never reads: every
// worker branch, its own restored by name, and for a write leg the session
// worktrees and drafts its sources live in, since it works from its private copy.
func WorkerReadDenyRoots(writeLeg bool) []string {
	dir, err := configdir.Root()
	if err != nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	out := []string{enginepaths.WorkerBranchesRootUnder(dir)}
	if writeLeg {
		out = append(out, enginepaths.SessionWorktreesRootUnder(dir), enginepaths.DraftsRootUnder(dir))
	}
	return out
}

// secretReadDenyDisabled reports an explicit read-floor opt-out.
func secretReadDenyDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("LYCAON_SANDBOX_DENY_READ"))) {
	case "off", "none", "disable", "disabled":
		return true
	}
	return false
}

// requireReadFloorResolvable checks inputs before emitting the read floor.
func requireReadFloorResolvable() error {
	if !secretReadDenyDisabled() {
		if _, err := configdir.UserConfigDir(); err != nil {
			return fmt.Errorf("confine: control-plane read floor unresolvable: %w", err)
		}
	}
	// Key-material inputs remain required after a control-plane opt-out.
	if !homeRelPathsResolvable(installedKeyMaterial().Paths) {
		return fmt.Errorf("confine: key-material read floor unresolvable: home directory unreadable")
	}
	return nil
}

// homeRelPathsResolvable reports whether every ~/-relative entry can be
// joined onto a home directory.
func homeRelPathsResolvable(paths []string) bool {
	needsHome := false
	for _, p := range paths {
		if strings.HasPrefix(strings.TrimSpace(p), "~/") {
			needsHome = true
			break
		}
	}
	if !needsHome {
		return true
	}
	home, err := os.UserHomeDir()
	return err == nil && strings.TrimSpace(home) != ""
}

func SecretReadDenyRoots() []string {
	if secretReadDenyDisabled() {
		return nil
	}
	return resolveEach(append(controlPlaneReadDenyRoots(), configuredReadDenyRoots()...))
}

func configuredReadDenyRoots() []string {
	env := strings.TrimSpace(os.Getenv("LYCAON_SANDBOX_DENY_READ"))
	var roots []string
	for _, entry := range filepath.SplitList(env) {
		if strings.TrimSpace(entry) != "" {
			roots = append(roots, entry)
		}
	}
	return roots
}

// traversalAncestors returns denied parents needed for path traversal.
func traversalAncestors(deny, allow []string) []string {
	sep := string(filepath.Separator)
	inDeny := func(p string) bool {
		for _, d := range deny {
			d = filepath.Clean(d)
			if p == d || strings.HasPrefix(p, d+sep) {
				return true
			}
		}
		return false
	}
	seen := map[string]bool{}
	var out []string
	for _, a := range allow {
		for dir := filepath.Dir(filepath.Clean(a)); inDeny(dir); dir = filepath.Dir(dir) {
			if !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
			if parent := filepath.Dir(dir); parent == dir {
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// SecretReadAllowBackRoots returns readable workspace carve-outs.
func SecretReadAllowBackRoots() []string {
	if secretReadDenyDisabled() {
		return nil
	}
	return resolveEach(agentWorkspaceRootsUnderControlPlane())
}

// agentWorkspaceRootsUnderControlPlane returns the engine-managed workspaces
// inside the state tree, independent of the read-floor switch.
func agentWorkspaceRootsUnderControlPlane() []string {
	dir, err := configdir.Root()
	if err != nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	roots := enginepaths.AgentWorkspaceRootsUnder(dir)
	for _, folder := range placementFolders(dir) {
		roots = append(roots, folder.BranchesRoot())
	}
	return roots
}

// placementFolders are reachable worker branch folders on other volumes. A folder
// on an absent volume has nothing to protect, and its path cannot be resolved.
func placementFolders(stateRoot string) []workerplacement.Folder {
	folders, err := workerplacement.AvailableFolders(stateRoot)
	if err != nil {
		return nil
	}
	return folders
}

// controlPlaneReadDenyRoots returns the host-managed configuration tree.
func controlPlaneReadDenyRoots() []string {
	dir, err := configdir.Root()
	if err != nil || strings.TrimSpace(dir) == "" {
		return nil
	}
	roots := []string{dir}
	for _, folder := range placementFolders(dir) {
		roots = append(roots, folder.Path)
	}
	return roots
}

// controlPlaneReadDenyRootsResolved canonicalizes the state-tree roots. It
// resolves live on every call: the config dir may be a symlink retargeted at
// runtime, and classification must recheck it rather than retain a stale root.
func controlPlaneReadDenyRootsResolved() []string {
	return resolveEach(controlPlaneReadDenyRoots())
}

// resolveEach canonicalizes missing paths through their existing ancestor.
func resolveEach(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if rp := fspath.CanonicalPath(p); rp != "" {
			out = append(out, rp)
		} else {
			out = append(out, p)
		}
	}
	return out
}
