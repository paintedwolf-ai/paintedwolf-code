package confine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/toolchain"
)

// standardCacheDataRoots composes platform conventions, the toolchain
// catalog's residual state and shared write authority.
func standardCacheDataRoots() []string {
	home, _ := os.UserHomeDir()
	candidates := platformCacheDataRoots(home)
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

// cacheConventionRoots is the OS cache convention: XDG_CACHE_HOME, then
// ~/.cache. Every platform makes both default write roots.
func cacheConventionRoots(home string) []string {
	return []string{os.Getenv("XDG_CACHE_HOME"), homePath(home, ".cache")}
}

// CacheConventionDir is the cache directory toolchain caches are pointed
// below: the first cache convention root that exists outside shared temp, or
// "" when none does. A missing root grants nothing and shared temp closes
// cache writes, so a cache pointed there could not be created; the toolchain
// keeps its own default instead.
func CacheConventionDir() string {
	home, _ := os.UserHomeDir()
	for _, root := range cacheConventionRoots(home) {
		if !filepath.IsAbs(root) {
			continue
		}
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		resolved := fspath.CanonicalPath(root)
		if !slices.ContainsFunc(HostTemporaryLocations(), func(location string) bool {
			return PathAtOrUnder(resolved, location) || PathAtOrUnder(location, resolved)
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
	explicit := resolveEach(slices.Concat(c.Roots, c.GrantedWriteRoots, grantedWriteRoots(c.ProjectID), environmentWriteRoots(), c.privateWorkRoots()))
	for _, location := range HostTemporaryLocations() {
		if underAny(location, explicit) {
			continue
		}
		overlaps := slices.ContainsFunc(roots, func(root string) bool {
			return !underAny(root, explicit) && (PathAtOrUnder(root, location) || PathAtOrUnder(location, root))
		})
		if !overlaps {
			continue
		}
		var except []string
		for _, root := range explicit {
			if PathStrictlyUnder(root, location) {
				except = append(except, root)
			}
		}
		r.add(fsRule{op: opWrite, matches: []fsMatch{{subpath: location, except: except, layer: FloorOutsideWriteRoots}}})
	}
}
