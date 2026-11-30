package confine

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/fspath"
)

// underSecretReadDeny reports whether path sits in the control-plane read floor.
// Comparison folds case where the filesystem does — see path_case.go.
func underSecretReadDeny(path string) bool {
	return underAny(path, SecretReadDenyRoots()) && !underSecretReadAllowBack(path)
}

func underSecretReadAllowBack(path string) bool {
	return underAny(path, SecretReadAllowBackRoots())
}

// Store descendants stay protected within an admitted standing root.
func attachedWriteRootForbidden(path string) bool {
	return controlPlaneContains(path) || underConfiguredReadDeny(path) ||
		underAny(path, KeyMaterialWritePaths()) || underAny(path, CredentialStorePaths())
}

func underConfiguredReadDeny(path string) bool {
	if secretReadDenyDisabled() {
		return false
	}
	return underAny(path, resolveEach(configuredReadDenyRoots())) && !underSecretReadAllowBack(path)
}

// PathObservationRestricted keeps protected paths out of automatic project discovery.
func PathObservationRestricted(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	return attachedWriteRootForbidden(fspath.CanonicalPath(path))
}

// NormalizeWriteRootKey returns a stable deny-set / pending-map key for a write root.
func NormalizeWriteRootKey(root string) string {
	return filepath.Clean(strings.TrimSpace(root))
}

// defaultRootContainsStateFolder drops an OS default root above the state folder.
// Placement folders have their own write floor.
func defaultRootContainsStateFolder(path string) bool {
	dir, err := configdir.Root()
	if err != nil || strings.TrimSpace(dir) == "" {
		return false
	}
	return PathAtOrUnder(fspath.CanonicalPath(dir), path)
}

func defaultRootAbovePlacementOnly(path string) bool {
	if defaultRootContainsStateFolder(path) {
		return false
	}
	for _, root := range osDefaultWriteRoots() {
		if fspath.CanonicalPath(root) == path {
			return true
		}
	}
	return false
}

// WriteRootContainsControlPlane reports whether a root covers host state.
func WriteRootContainsControlPlane(path string) bool {
	return writeRootContainsStateTree(fspath.CanonicalPath(path))
}

func writeRootContainsStateTree(path string) bool {
	for _, state := range controlPlaneReadDenyRootsResolved() {
		if PathAtOrUnder(state, path) {
			return true
		}
	}
	return false
}

// controlPlaneAncestorPins protects directory entries whose movement would
// carry host state out of its protected location.
func controlPlaneAncestorPins(writeRoots, controlTops []string) []string {
	var pins []string
	for _, top := range controlTops {
		for path := filepath.Dir(top); filepath.Dir(path) != path; path = filepath.Dir(path) {
			if underAny(path, writeRoots) && !slices.Contains(pins, path) {
				pins = append(pins, path)
			}
		}
	}
	slices.Sort(pins)
	return pins
}
