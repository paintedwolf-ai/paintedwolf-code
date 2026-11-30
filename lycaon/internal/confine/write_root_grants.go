package confine

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"

	"github.com/lycaon/lycaon/internal/fspath"
)

// grantedWriteRootsSource supplies live durable write-root grants.
var grantedWriteRootsSource atomic.Pointer[func(projectID string) []string]

// SetGrantedWriteRootsSource installs the durable write_root grant source.
func SetGrantedWriteRootsSource(fn func(projectID string) []string) {
	if fn == nil {
		grantedWriteRootsSource.Store(nil)
		return
	}
	grantedWriteRootsSource.Store(&fn)
}

func grantedWriteRoots(projectID string) []string {
	fn := grantedWriteRootsSource.Load()
	if fn == nil {
		return nil
	}
	return (*fn)(projectID)
}

// Write-root validation codes are shared by every entry point.
const (
	WriteRootCodeNotAbsolute   = "write_root_not_absolute"
	WriteRootCodeSecretStore   = "write_root_under_secret_store"
	WriteRootCodeControlPlane  = "write_root_under_control_plane"
	WriteRootCodeContainsState = "write_root_contains_control_plane"
)

// ControlPlaneTree reports whether path lies in the host's own state tree,
// outside the agent workspaces the engine manages there. The tree is a fact of
// the install; the read-floor switch decides only whether reads of it are refused.
func ControlPlaneTree(path string) bool {
	p := filepath.Clean(strings.TrimSpace(path))
	if p == "" || p == "." {
		return false
	}
	return controlPlaneContains(fspath.CanonicalPath(p))
}

func controlPlaneContains(canonicalPath string) bool {
	return underAny(canonicalPath, controlPlaneReadDenyRootsResolved()) &&
		!underAny(canonicalPath, resolveEach(agentWorkspaceRootsUnderControlPlane()))
}

// ControlPlane is a snapshot of the control-plane layout for callers that ask
// about many paths at once.
type ControlPlane struct {
	// Tops are the state tree and each registered worker placement folder.
	Tops []string
	// Workspaces are the agent workspaces inside Tops, which are not control plane.
	Workspaces []string
}

// CurrentControlPlane resolves the layout from current host facts.
func CurrentControlPlane() ControlPlane {
	return ControlPlane{
		Tops:       controlPlaneReadDenyRootsResolved(),
		Workspaces: resolveEach(agentWorkspaceRootsUnderControlPlane()),
	}
}

// Contains reports whether canonical path p is control plane.
func (c ControlPlane) Contains(p string) bool {
	return !underAny(p, c.Workspaces) && underAny(p, c.Tops)
}

// Meets reports whether canonical path p is, contains or lies inside control plane.
func (c ControlPlane) Meets(p string) bool {
	if c.Contains(p) {
		return true
	}
	for _, top := range c.Tops {
		if PathAtOrUnder(top, p) {
			return true
		}
	}
	return false
}

// ControlPlanePathDenied is the one verdict the approval gate and the path
// resolver share, so a denied path neither mints a card nor resolves through a grant.
// sessionScratch is the invocation's own scratch root; like the confinement floor,
// the verdict leaves it to the invocation and still denies every other session's.
func ControlPlanePathDenied(path string, write bool, sessionScratch, sessionOutput string) bool {
	p := filepath.Clean(strings.TrimSpace(path))
	if p == "." {
		return false
	}
	canonical := fspath.CanonicalPath(p)
	if !write {
		if !underSecretReadDeny(canonical) {
			return false
		}
		return !filepath.IsAbs(p) ||
			(!withinCanonicalSessionDirectory(canonical, sessionScratch) &&
				!withinCanonicalSessionDirectory(canonical, sessionOutput))
	}
	if writeRootContainsStateTree(canonical) {
		return true
	}
	if filepath.IsAbs(p) && withinCanonicalSessionDirectory(canonical, sessionScratch) {
		return false
	}
	return controlPlaneContains(canonical)
}

// ControlPlaneWriteRootDenied checks a declaration to grant a folder. A
// reviewed ancestor grant keeps the control-plane floors and ancestor pins.
func ControlPlaneWriteRootDenied(root, sessionScratch string) bool {
	if WithinSessionDirectory(root, sessionScratch) {
		return WriteRootContainsControlPlane(root)
	}
	return ControlPlaneWriteDenied(root)
}

// SessionScratchOwner names the session scratch folder holding path, if any,
// under the host's current state root.
func SessionScratchOwner(path string) (scratch, folderName string, ok bool) {
	state, err := configdir.Root()
	if err != nil || strings.TrimSpace(state) == "" {
		return "", "", false
	}
	return enginepaths.SessionScratchOwner(fspath.CanonicalPath(state), fspath.CanonicalPath(path))
}

// WithinSessionDirectory reports whether path lies in a session folder.
func WithinSessionDirectory(path, directory string) bool {
	p := filepath.Clean(strings.TrimSpace(path))
	return filepath.IsAbs(p) && withinCanonicalSessionDirectory(fspath.CanonicalPath(p), directory)
}

func withinCanonicalSessionDirectory(canonicalPath, directory string) bool {
	root := filepath.Clean(strings.TrimSpace(directory))
	return filepath.IsAbs(root) && PathAtOrUnder(canonicalPath, fspath.CanonicalPath(root))
}

// ControlPlaneReadDenied refuses active host reads outside managed workspaces.
func ControlPlaneReadDenied(root string) bool {
	p := filepath.Clean(strings.TrimSpace(root))
	if p == "" || p == "." {
		return false
	}
	return underSecretReadDeny(fspath.CanonicalPath(p))
}

// ControlPlaneWriteDenied refuses writes to active host inputs. The state tree
// stays write-denied when the read floor is switched off.
func ControlPlaneWriteDenied(root string) bool {
	p := filepath.Clean(strings.TrimSpace(root))
	if p == "" || p == "." {
		return false
	}
	p = fspath.CanonicalPath(p)
	if ControlPlaneTree(p) || ControlPlaneReadDenied(p) {
		return true
	}
	exe, err := os.Executable()
	return err == nil && PathEqual(p, fspath.CanonicalPath(exe))
}

// AttachedWriteRootRefused validates standing write roots.
func AttachedWriteRootRefused(root string) (refused bool, code string) {
	p, structuralCode := writeRootStructuralRefusal(root)
	if structuralCode != "" {
		return true, structuralCode
	}
	// Resolve aliases before comparing protected roots.
	return attachedCanonicalWriteRootRefused(fspath.CanonicalPath(p))
}

func attachedCanonicalWriteRootRefused(path string) (bool, string) {
	if attachedWriteRootForbidden(path) {
		return true, WriteRootCodeSecretStore
	}
	return false, ""
}

// GrantedWriteRootRefused validates reviewed write-root leases.
func GrantedWriteRootRefused(root string) (refused bool, code string) {
	p, structuralCode := writeRootStructuralRefusal(root)
	if structuralCode != "" {
		return true, structuralCode
	}
	resolved := fspath.CanonicalPath(p)
	if ControlPlaneWriteDenied(resolved) {
		return true, WriteRootCodeControlPlane
	}
	if ClassifyBlockedWrite(resolved).Kind != WriteSubjectOrdinary {
		return true, WriteRootCodeSecretStore
	}
	return false, ""
}

// writeRootStructuralRefusal rejects malformed roots.
func writeRootStructuralRefusal(root string) (cleaned, code string) {
	p := filepath.Clean(strings.TrimSpace(root))
	if p == "" || p == "." {
		return "", WriteRootCodeNotAbsolute
	}
	if !filepath.IsAbs(p) && !isWindowsAbsPath(p) {
		return "", WriteRootCodeNotAbsolute
	}
	return p, ""
}
