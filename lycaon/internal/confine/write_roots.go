package confine

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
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

// WorkspaceRoots separates session storage from a single invocation’s private stage.
type WorkspaceRoots struct {
	SessionScratch string
	SessionOutput  string
	Action         ActionWorkspace `json:"-"`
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
	path, err := os.MkdirTemp(parent, "action-")
	return ActionWorkspace{path: path}, err
}

func (w ActionWorkspace) Path() string { return w.path }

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
	return WriteRootsForBoundary(c.ProjectID, c.Roots, granted, c.Workspaces.SessionScratch)
}

// WriteRootsForBoundary is the write profile for one confinement: attached
// roots, session scratch, OS caches, durable grants, and per-action granted overlays.
func WriteRootsForBoundary(projectID string, projectRoots, granted []string, sessionScratchRoot string) ([]string, error) {
	return filesystemRoots(projectID, projectRoots, granted, sessionScratchRoot, osDefaultWriteRoots())
}

func filesystemRoots(projectID string, projectRoots, granted []string, sessionScratchRoot string, defaults []string) ([]string, error) {
	roots := []string{}
	add := func(p string) {
		if strings.TrimSpace(p) == "" {
			return
		}
		cp := fspath.CanonicalPath(p)
		if cp != "" {
			roots = append(roots, cp)
		}
		// Seatbelt checks paths before symlink traversal; register both raw and canonical Darwin aliases.
		if runtime.GOOS == "darwin" {
			for _, alias := range []string{"/var", "/tmp"} {
				if rest, ok := pathUnder(cp, "/private"+alias); ok {
					roots = append(roots, alias+rest)
				}
				if _, ok := pathUnder(filepath.Clean(p), alias); ok {
					roots = append(roots, filepath.Clean(p))
				}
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
		if PathAtOrUnder(p, r) {
			return true
		}
	}
	return false
}

// darwinAliasedPaths adds /tmp and /var aliases for /private/tmp and /private/var
// paths on macOS, where Seatbelt checks paths before symlink traversal.
func darwinAliasedPaths(paths []string) []string {
	if runtime.GOOS != "darwin" || len(paths) == 0 {
		return paths
	}
	out := make([]string, 0, len(paths)*2)
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		out = append(out, p)
		for _, alias := range []string{"/var", "/tmp"} {
			if rest, ok := pathUnder(p, "/private"+alias); ok {
				out = append(out, alias+rest)
			}
		}
	}
	return out
}

// NativeFilesystemRootForPath preserves default read scope while limiting writes to reviewed and session roots.
func NativeFilesystemRootForPath(projectID string, roots, granted []string, sessionScratch, path string, write bool) (string, error) {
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
	allowed, err := filesystemRoots(projectID, roots, granted, sessionScratch, defaults)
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
