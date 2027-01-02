package confine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/toolchain"
)

// platformRootLayout declares platform user cache and state roots once per OS
// so confinement defaults and outside-observation exclusions share one
// authoritative definition without altering OS write permissions.
type platformRootLayout struct {
	Cache []string
	State []string
}

func platformRoots(home string) platformRootLayout {
	cache := []string{os.Getenv("XDG_CACHE_HOME"), homePath(home, ".cache")}
	if userCacheSubdir != "" {
		// The platform user cache leads, as toolchains default there.
		cache = append([]string{homePath(home, userCacheSubdir)}, cache...)
	}
	return platformRootLayout{
		Cache: cache,
		State: []string{os.Getenv("XDG_STATE_HOME"), homePath(home, ".local/state")},
	}
}

// User data also holds launchers, so only caches and platform-approved state are writable.
func standardCacheDataRoots() []string {
	home, _ := os.UserHomeDir()
	layout := platformRoots(home)
	candidates := layout.Cache
	if writableState {
		candidates = append(candidates, layout.State...)
	}
	candidates = append(candidates, toolchain.ResidualRoots()...)
	candidates = append(candidates, environmentWriteRoots()...)
	roots := []string{}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) != "" {
			roots = append(roots, candidate)
		}
	}
	return roots
}

// CacheConventionDir selects an existing cache root outside shared temporary storage.
func CacheConventionDir() string {
	home, _ := os.UserHomeDir()
	for _, root := range platformRoots(home).Cache {
		if !filepath.IsAbs(root) {
			continue
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		resolved := fspath.CanonicalPath(root)
		if !slices.ContainsFunc(HostTemporaryLocations(), func(location string) bool {
			return fspath.PathAtOrUnder(resolved, location) || fspath.PathAtOrUnder(location, resolved)
		}) {
			return root
		}
	}
	return ""
}

func homePath(home, relative string) string {
	if home == "" {
		return ""
	}
	return filepath.Join(home, relative)
}

// HostTemporaryLocations returns the canonical machine temp directories.
func HostTemporaryLocations() []string {
	var locations []string
	for _, path := range []string{"/tmp", "/var/tmp", os.TempDir(), platformUserTemp()} {
		if !filepath.IsAbs(path) {
			continue
		}
		location := fspath.CanonicalPath(path)
		if location != "" && filepath.Dir(location) != location && !slices.Contains(locations, location) {
			locations = append(locations, location)
		}
	}
	return locations
}

// A cache grant can overlap shared temp in either direction.
func (r *FilesystemRules) closeTemporaryCacheOverlap(c Confinement, roots []string) {
	explicit := resolveEach(slices.Concat(c.Roots, c.GrantedWriteRoots, environmentWriteRoots(), c.privateWorkRoots()))
	for _, location := range HostTemporaryLocations() {
		if underAny(location, explicit) {
			continue
		}
		overlaps := slices.ContainsFunc(roots, func(root string) bool {
			return !underAny(root, explicit) && (fspath.PathAtOrUnder(root, location) || fspath.PathAtOrUnder(location, root))
		})
		if !overlaps {
			continue
		}
		var except []string
		for _, root := range explicit {
			if fspath.PathStrictlyUnder(root, location) {
				except = append(except, root)
			}
		}
		r.add(fsRule{op: opWrite, matches: []fsMatch{{subpath: location, except: except, layer: FloorOutsideWriteRoots}}})
	}
}

// OutsideObservationExcludedRoots returns host-defined roots excluded from
// outside-project recording and directory observation: key material,
// credential stores, configured read-deny roots, platform cache/state stores,
// toolchain state, and environment write roots.
func OutsideObservationExcludedRoots() []string {
	home, _ := os.UserHomeDir()
	layout := platformRoots(home)
	var roots []string
	roots = append(roots, KeyMaterialWritePaths()...)
	roots = append(roots, KeyMaterialReadDenyPaths()...)
	roots = append(roots, CredentialStorePaths()...)
	if !secretReadDenyDisabled() {
		roots = append(roots, configuredReadDenyRoots()...)
	}
	roots = append(roots, layout.Cache...)
	roots = append(roots, layout.State...)
	if userCache := strings.TrimSpace(platformUserCache()); filepath.IsAbs(userCache) {
		roots = append(roots, userCache)
	}
	roots = append(roots, toolchain.ResidualRoots()...)
	roots = append(roots, environmentWriteRoots()...)
	return roots
}
