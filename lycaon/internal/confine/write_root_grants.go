package confine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
)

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
	if strings.TrimSpace(path) == "" {
		return false
	}
	p := filepath.Clean(path)
	if p == "" || p == "." {
		return false
	}
	return controlPlaneContains(fspath.CanonicalPath(p))
}

func controlPlaneContains(canonicalPath string) bool {
	return underAny(canonicalPath, controlPlaneReadDenyRootsResolved()) &&
		!underAny(canonicalPath, resolveEach(agentWorkspaceRootsUnderControlPlane()))
}

// LandingTargetDenial says why a canonical landing entry cannot be written.
type LandingTargetDenial string

const (
	// LandingTargetAllowed means the entry is not blocked by host or credential floors.
	LandingTargetAllowed LandingTargetDenial = ""
	// LandingTargetHostStorage means the entry belongs to host storage and stays closed without exception.
	LandingTargetHostStorage LandingTargetDenial = "host_storage"
	// LandingTargetProtectedPath means the entry is in key-material or credential-stores
	// and needs exact-path write approval for the chat.
	LandingTargetProtectedPath LandingTargetDenial = "protected_path"
)

// ControlPlane is a snapshot of the control-plane and protected-path layout
// for callers that ask about many paths at once.
type ControlPlane struct {
	// Tops are the state tree and each registered worker placement folder.
	Tops []string
	// Workspaces are the agent workspaces inside Tops, which are not control plane.
	Workspaces []string

	configuredReadDeny []string
	readAllowBack      []string
	executable         string
	keyMaterial        []string
	credentialStores   []credentialStoreEntry
	approvedExact      []string
}

type credentialStoreEntry struct {
	path string
	dir  string
	base string
}

// CurrentControlPlane resolves the control-plane and protected-path layout once
// from current host facts.
func CurrentControlPlane() ControlPlane {
	cp := ControlPlane{
		Tops:        controlPlaneReadDenyRootsResolved(),
		Workspaces:  resolveEach(agentWorkspaceRootsUnderControlPlane()),
		keyMaterial: KeyMaterialWritePaths(),
	}
	if !secretReadDenyDisabled() {
		cp.configuredReadDeny = resolveEach(configuredReadDenyRoots())
		cp.readAllowBack = SecretReadAllowBackRoots()
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		cp.executable = fspath.CanonicalPath(exe)
	}
	for _, store := range CredentialStorePaths() {
		store = filepath.Clean(store)
		if store == "" || store == "." {
			continue
		}
		cp.credentialStores = append(cp.credentialStores, credentialStoreEntry{
			path: store,
			dir:  filepath.Dir(store),
			base: filepath.Base(store),
		})
	}
	return cp
}

// WithApprovedWritePaths returns a copy of c that opens key-material and
// credential-stores entries covered by exact-path write approvals for a chat.
// Host storage stays closed without exception.
func (c ControlPlane) WithApprovedWritePaths(paths []string) ControlPlane {
	if len(paths) == 0 {
		return c
	}
	approved := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		p = filepath.Clean(p)
		if !filepath.IsAbs(p) && !isWindowsAbsPath(p) {
			continue
		}
		approved = append(approved, fspath.CanonicalPath(p))
	}
	c.approvedExact = approved
	return c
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

// ClassifyLandingTarget reports whether landing a change at canonical entry path p
// is forbidden and why. Folders above p are already resolved; the last component
// is not followed, so replacing or removing a symlink is judged by the link's own
// path rather than its target. When allowAncestorMkdir is true (only changing an
// existing directory's mode without removing or replacing its contents), an ancestor
// of host storage or of a credential/key path stays allowed; paths inside those
// floors are denied unless opened by exact-path approval on key-material or
// credential-stores.
func (c ControlPlane) ClassifyLandingTarget(p string, allowAncestorMkdir bool) LandingTargetDenial {
	if strings.TrimSpace(p) == "" {
		return LandingTargetAllowed
	}
	p = filepath.Clean(p)
	if !filepath.IsAbs(p) && !isWindowsAbsPath(p) {
		return LandingTargetHostStorage
	}
	if c.Contains(p) {
		return LandingTargetHostStorage
	}
	if len(c.configuredReadDeny) > 0 && underAny(p, c.configuredReadDeny) && !underAny(p, c.readAllowBack) {
		return LandingTargetHostStorage
	}
	if c.executable != "" && PathEqual(p, c.executable) {
		return LandingTargetHostStorage
	}
	if !allowAncestorMkdir && c.Meets(p) {
		return LandingTargetHostStorage
	}
	if underAny(p, c.keyMaterial) {
		if c.exactApproved(p) {
			return LandingTargetAllowed
		}
		return LandingTargetProtectedPath
	}
	if target, ok := c.credentialTarget(p); ok {
		if c.exactApproved(target) {
			return LandingTargetAllowed
		}
		return LandingTargetProtectedPath
	}
	if !allowAncestorMkdir {
		for _, km := range c.keyMaterial {
			if strings.TrimSpace(km) != "" && PathAtOrUnder(km, p) && !c.exactApproved(km) {
				return LandingTargetProtectedPath
			}
		}
		for _, store := range c.credentialStores {
			if PathAtOrUnder(store.path, p) && !c.exactApproved(store.path) {
				return LandingTargetProtectedPath
			}
		}
	}
	return LandingTargetAllowed
}

// LandingTargetDenied reports whether landing a change at canonical entry path p is
// forbidden.
func (c ControlPlane) LandingTargetDenied(p string, allowAncestorMkdir bool) bool {
	return c.ClassifyLandingTarget(p, allowAncestorMkdir) != LandingTargetAllowed
}

func (c ControlPlane) exactApproved(p string) bool {
	for _, approved := range c.approvedExact {
		if PathEqual(p, approved) {
			return true
		}
	}
	return false
}

func (c ControlPlane) credentialTarget(p string) (string, bool) {
	if len(c.credentialStores) == 0 {
		return "", false
	}
	dir, base := filepath.Split(p)
	dir = filepath.Clean(dir)
	for _, store := range c.credentialStores {
		if PathEqual(store.dir, dir) && NameContains(store.path, base, store.base) {
			return store.path, true
		}
	}
	for _, store := range c.credentialStores {
		if PathAtOrUnder(p, store.path) {
			return p, true
		}
	}
	return "", false
}

// ControlPlanePathDenied is the one verdict the approval gate and the path
// resolver share, so a denied path neither mints a card nor resolves through a grant.
// sessionScratch is the invocation's own scratch root; like the confinement floor,
// the verdict leaves it to the invocation and still denies every other session's.
func ControlPlanePathDenied(path string, write bool, sessionScratch, sessionOutput string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	p := filepath.Clean(path)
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
	if strings.TrimSpace(path) == "" {
		return false
	}
	p := filepath.Clean(path)
	return filepath.IsAbs(p) && withinCanonicalSessionDirectory(fspath.CanonicalPath(p), directory)
}

func withinCanonicalSessionDirectory(canonicalPath, directory string) bool {
	if strings.TrimSpace(directory) == "" {
		return false
	}
	root := filepath.Clean(directory)
	return filepath.IsAbs(root) && PathAtOrUnder(canonicalPath, fspath.CanonicalPath(root))
}

// ControlPlaneReadDenied refuses active host reads outside managed workspaces.
func ControlPlaneReadDenied(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	p := filepath.Clean(root)
	if p == "" || p == "." {
		return false
	}
	return underSecretReadDeny(fspath.CanonicalPath(p))
}

// ControlPlaneWriteDenied refuses writes to active host inputs. The state tree
// stays write-denied when the read floor is switched off.
func ControlPlaneWriteDenied(root string) bool {
	if strings.TrimSpace(root) == "" {
		return false
	}
	p := filepath.Clean(root)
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

// GrantedWriteRootRefused validates reviewed write-root leases. The boundary
// already opens sessionScratch, so a lease inside it is not control plane.
func GrantedWriteRootRefused(root, sessionScratch string) (refused bool, code string) {
	p, structuralCode := writeRootStructuralRefusal(root)
	if structuralCode != "" {
		return true, structuralCode
	}
	resolved := fspath.CanonicalPath(p)
	if ControlPlaneWriteRootDenied(resolved, sessionScratch) {
		return true, WriteRootCodeControlPlane
	}
	if ClassifyBlockedWrite(resolved).Kind != WriteSubjectOrdinary {
		return true, WriteRootCodeSecretStore
	}
	return false, ""
}

// writeRootStructuralRefusal rejects malformed roots.
func writeRootStructuralRefusal(root string) (cleaned, code string) {
	if strings.TrimSpace(root) == "" {
		return "", WriteRootCodeNotAbsolute
	}
	p := filepath.Clean(root)
	if p == "" || p == "." {
		return "", WriteRootCodeNotAbsolute
	}
	if !filepath.IsAbs(p) && !isWindowsAbsPath(p) {
		return "", WriteRootCodeNotAbsolute
	}
	return p, ""
}

// ErrWriteRootRefused marks a root rejected at an execution boundary.
var ErrWriteRootRefused = errors.New("confine: write root refused")

// WriteRootRefusalError carries a refusal code and path.
type WriteRootRefusalError struct {
	Path string
	Code string
}

func (e *WriteRootRefusalError) Error() string {
	if e == nil || e.Code == "" {
		return ErrWriteRootRefused.Error()
	}
	return fmt.Sprintf("%s: %s", ErrWriteRootRefused, e.Code)
}

func (e *WriteRootRefusalError) Unwrap() error { return ErrWriteRootRefused }

// ValidateAttachedWriteRoots rejects unsafe standing roots without changing
// their durable records.
func ValidateAttachedWriteRoots(roots []string) *WriteRootRefusalError {
	return validateWriteRootList(roots, func(path string) (bool, string) {
		if _, code := writeRootStructuralRefusal(path); code != "" {
			return true, code
		}
		return attachedCanonicalWriteRootRefused(path)
	})
}

// ValidateGrantedWriteRoots rejects per-action lease roots the boundary could
// not apply.
func ValidateGrantedWriteRoots(roots []string, sessionScratch string) *WriteRootRefusalError {
	return validateWriteRootList(roots, func(path string) (bool, string) {
		return GrantedWriteRootRefused(path, sessionScratch)
	})
}

// validateWriteRootList applies one refusal rule to canonical roots.
func validateWriteRootList(roots []string, refusal func(string) (bool, string)) *WriteRootRefusalError {
	for _, root := range normalizePathList(roots) {
		canonical := fspath.CanonicalPath(root)
		if canonical == "" {
			continue
		}
		if refused, code := refusal(canonical); refused {
			return &WriteRootRefusalError{Path: root, Code: code}
		}
	}
	return nil
}

// validateEffectiveWriteRoots checks the final canonical write authority.
func validateEffectiveWriteRoots(roots, explicit []string) *WriteRootRefusalError {
	for _, root := range normalizePathList(roots) {
		resolved := fspath.CanonicalPath(root)
		if resolved == "" || !filepath.IsAbs(resolved) {
			return &WriteRootRefusalError{Path: root, Code: WriteRootCodeNotAbsolute}
		}
		if writeRootContainsStateTree(resolved) && !slices.Contains(explicit, resolved) && !defaultRootAbovePlacementOnly(resolved) {
			return &WriteRootRefusalError{Path: root, Code: WriteRootCodeContainsState}
		}
	}
	return nil
}
