package confine

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/toolchain"
)

func isWindowsAbsPath(path string) bool {
	if len(path) < 2 {
		return false
	}
	return path[1] == ':'
}

func osDefaultWriteRoots() []string {
	return append(standardCacheDataRoots(), platformUserCache())
}

// DefaultWriteRootHolds reports whether path lies at or under an OS default
// write root.
func DefaultWriteRootHolds(path string) bool {
	return PathWithinRoots(path, osDefaultWriteRoots())
}

// WorkspaceRoots separates session storage from a single invocation’s private stage.
type WorkspaceRoots struct {
	SessionScratch string
	SessionOutput  string
	Action         ActionWorkspace `json:"-"`
	// OwnRootsOnly leaves out the standing cache and temporary folders.
	OwnRootsOnly bool
}

// ActionWorkspace holds a private working directory for one tool invocation.
type ActionWorkspace struct{ path string }

func NewActionWorkspace() (ActionWorkspace, error) {
	root, err := configdir.UserConfigDir()
	if err != nil {
		return ActionWorkspace{}, err
	}
	parent := enginepaths.ActionWorkRootUnder(root)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return ActionWorkspace{}, err
	}
	path, err := os.MkdirTemp(parent, osprocess.TagWithBoot(enginepaths.ActionWorkPrefix))
	return ActionWorkspace{path: path}, err
}

func (w ActionWorkspace) Path() string { return w.path }

// RootSource is why a boundary opens a directory.
type RootSource string

const (
	RootAttached     RootSource = "attached_root"
	RootScratch      RootSource = "scratch"
	RootGrant        RootSource = "grant"
	RootPackageStore RootSource = "package_store"
	RootCache        RootSource = "cache"
)

// SandboxRoot is one access the boundary allows at a path it was opened for.
type SandboxRoot struct {
	Path   string
	Access FilesystemAccess
	Source RootSource
}

// SandboxRoots lists the paths req's boundary was opened for, each with the
// accesses that boundary's own rules allow there. A path they refuse to read
// is absent. ok is false when no boundary can be established.
func SandboxRoots(req Request) ([]SandboxRoot, bool) {
	c, ok := ConfinementFor(req, "inventory")
	if !ok {
		return nil, false
	}
	if c.HostExecution {
		return []SandboxRoot{{Path: "/", Access: AccessRead, Source: RootGrant}, {Path: "/", Access: AccessWrite, Source: RootGrant}}, true
	}
	rules, err := filesystemRules(*c)
	if err != nil {
		return nil, false
	}
	var out []SandboxRoot
	listed := map[string]bool{}
	for _, opened := range c.openedPaths() {
		for _, path := range opened.paths {
			if strings.TrimSpace(path) == "" {
				continue
			}
			path = fspath.CanonicalPath(path)
			if path == "" || listed[path] {
				continue
			}
			listed[path] = true
			if !rules.Verdict(AccessRead, path).Allowed {
				continue
			}
			out = append(out, SandboxRoot{Path: path, Access: AccessRead, Source: opened.source})
			if rules.Verdict(AccessWrite, path).Allowed {
				out = append(out, SandboxRoot{Path: path, Access: AccessWrite, Source: opened.source})
			}
		}
	}
	return out, true
}

type openedPaths struct {
	source RootSource
	paths  []string
}

// openedPaths groups the boundary's inputs by reason, the most specific first.
func (c Confinement) openedPaths() []openedPaths {
	protected := func(grants []ProtectedPathGrant) []string {
		var paths []string
		for _, g := range grants {
			paths = append(paths, g.ResolvedPath)
		}
		return paths
	}
	return []openedPaths{
		{RootAttached, c.Roots},
		{RootScratch, append(c.privateWorkRoots(), c.Workspaces.SessionOutput)},
		{RootGrant, slices.Concat(
			c.GrantedWriteRoots, c.GrantedPaths.WriteFiles, c.GrantedPaths.ReadRoots, c.GrantedPaths.ReadFiles,
			protected(c.ProtectedWriteGrants), protected(c.ProtectedReadGrants), environmentWriteRoots(),
		)},
		{RootPackageStore, toolchain.ResidualRoots()},
		{RootCache, osDefaultWriteRoots()},
	}
}

func (c Confinement) privateWorkRoots() []string {
	var paths []string
	for _, dir := range []string{c.Workspaces.SessionScratch, c.Workspaces.Action.Path()} {
		if dir != "" {
			paths = append(paths, fspath.CanonicalPath(dir))
		}
	}
	return paths
}

func (c Confinement) writeRoots() ([]string, error) {
	granted := c.GrantedWriteRoots
	if c.Workspaces.Action.Path() != "" {
		granted = append(slices.Clone(granted), c.Workspaces.Action.Path())
	}
	if c.Workspaces.OwnRootsOnly {
		return filesystemRoots(c.Roots, granted, c.Workspaces.SessionScratch, nil, platformRealization.pathAliases)
	}
	return WriteRootsForBoundary(c.Roots, granted, c.Workspaces.SessionScratch)
}

// WriteRootsForBoundary is the write profile for one confinement: attached
// roots, session scratch, OS caches, durable grants, and per-action granted overlays.
func WriteRootsForBoundary(projectRoots, granted []string, sessionScratchRoot string) ([]string, error) {
	return filesystemRoots(projectRoots, granted, sessionScratchRoot, osDefaultWriteRoots(), platformRealization.pathAliases)
}

func filesystemRoots(projectRoots, granted []string, sessionScratchRoot string, defaults []string, aliases []pathAlias) ([]string, error) {
	roots := []string{}
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		cp := fspath.CanonicalPath(p)
		if cp != "" {
			roots = appendAliasSpellings(roots, cp, aliases)
		}
		// The boundary matches a path before resolving its links, so a root
		// is registered under both spellings of each aliased directory.
		for _, alias := range aliases {
			if _, ok := pathUnder(filepath.Clean(p), alias.Link); ok {
				roots = append(roots, filepath.Clean(p))
			}
		}
	}
	for _, r := range projectRoots {
		add(r)
	}
	if sessionScratchRoot != "" {
		add(sessionScratchRoot)
	}
	for _, root := range defaults {
		if !defaultRootContainsStateFolder(fspath.CanonicalPath(root)) {
			add(root)
		}
	}
	// Reviewed grants arrive explicitly on the confinement request.
	reviewed := slices.Clone(granted)
	for _, r := range reviewed {
		add(r)
	}
	seen := map[string]bool{}
	out := []string{}
	for _, r := range roots {
		r = filepath.Clean(r)
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		out = append(out, r)
	}
	sort.Strings(out)
	explicit := resolveEach(reviewed)
	for _, root := range resolveEach(projectRoots) {
		if refused, _ := AttachedWriteRootRefused(root); !refused {
			explicit = append(explicit, root)
		}
	}
	if err := validateEffectiveWriteRoots(out, explicit); err != nil {
		return nil, err
	}
	return out, nil
}

// PathWithinRoots matches existing and not-yet-created paths.
func PathWithinRoots(path string, roots []string) bool {
	p := fspath.CanonicalPath(path)
	if p == "" {
		return false
	}
	for _, root := range roots {
		r := fspath.CanonicalPath(root)
		if r == "" {
			continue
		}
		if fspath.PathAtOrUnder(p, r) {
			return true
		}
	}
	return false
}

// appendAliasSpellings includes each declared link spelling for a canonical path.
func appendAliasSpellings(paths []string, canonical string, aliases []pathAlias) []string {
	paths = append(paths, canonical)
	for _, alias := range aliases {
		if rest, ok := pathUnder(canonical, alias.Target); ok {
			paths = append(paths, alias.Link+rest)
		}
	}
	return paths
}

func grantedWriteFileSpellings(files []string) []string {
	paths := make([]string, 0, len(files))
	for _, path := range resolveEach(files) {
		if strings.TrimSpace(path) != "" {
			paths = appendAliasSpellings(paths, path, platformRealization.pathAliases)
		}
	}
	return paths
}

// NativeFilesystemRootForPath preserves default read scope while limiting writes to reviewed and session roots.
func NativeFilesystemRootForPath(roots, granted []string, sessionScratch, path string, write bool) (string, error) {
	if !filepath.IsAbs(path) {
		return "", nil
	}
	abs := fspath.CanonicalPath(path)
	if abs == "" {
		return "", nil
	}
	// Floors stay closed under ordinary roots; only an explicit protected grant opens them.
	if ControlPlanePathDenied(abs, write, sessionScratch, "") {
		return "", nil
	}
	if write && ClassifyBlockedWrite(abs).Kind != WriteSubjectOrdinary {
		return "", nil
	}
	if !write && ClassifyBlockedWrite(abs).Kind == WriteSubjectKeyMaterial {
		return "", nil
	}
	var defaults []string
	if !write {
		defaults = osDefaultWriteRoots()
	}
	allowed, err := filesystemRoots(roots, granted, sessionScratch, defaults, platformRealization.pathAliases)
	if err != nil {
		return "", err
	}
	var best string
	for _, root := range allowed {
		rel, err := filepath.Rel(root, abs)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && len(root) > len(best) {
			best = root
		}
	}
	return best, nil
}

// UnrecordedRoots are the host folders whose changes source history never
// records outside a project: caches, tool data and the host's own state.
func UnrecordedRoots() []string {
	roots := controlPlaneReadDenyRootsResolved()
	for _, root := range osDefaultWriteRoots() {
		if canonical := fspath.CanonicalPath(root); canonical != "" {
			roots = append(roots, canonical)
		}
	}
	return roots
}

// realization is how a platform's boundary sees paths and the environment a
// confined process needs; each platform declares it in its own file.
type realization struct {
	// pathAliases are directory links the boundary matches before resolving
	// them; a root below a target is also registered under its link.
	pathAliases []pathAlias
	// xcrunCache is true where developer tool shims keep an xcrun lookup
	// cache that must move into a writable root.
	xcrunCache bool
}

// pathAlias is a directory link and its canonical target.
type pathAlias struct {
	Link, Target string
}
