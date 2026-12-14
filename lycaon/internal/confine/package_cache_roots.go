package confine

import (
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// platformRootLayout declares platform user cache and state roots once per OS
// so confinement defaults and outside-observation exclusions share one
// authoritative definition without altering OS write permissions.
type platformRootLayout struct {
	Cache []string
	State []string
}

// packageCacheHomeRelRoots are home-relative package stores allowed as default
// write roots. Each names the store, not the tool home, because install and bin
// directories execute outside the sandbox.
var packageCacheHomeRelRoots = []string{
	".bun/install/cache",
	".npm/_cacache",
	".cargo/registry",
	".cargo/git",
}

// packageCacheDataRelRoots are narrow package stores below the effective user
// data directory. Shared across all platforms for both default write roots and
// outside-observation exclusions without granting the parent data directory.
var packageCacheDataRelRoots = []string{
	"pnpm/store",
	"NuGet/http-cache",
	"NuGet/plugin-cache",
}

// packageCacheDataRootsUnder returns the narrow package store paths under base
// when base is an absolute directory path. It never returns base itself.
func packageCacheDataRootsUnder(base string) []string {
	if !filepath.IsAbs(base) {
		return nil
	}
	roots := make([]string, 0, len(packageCacheDataRelRoots))
	for _, rel := range packageCacheDataRelRoots {
		roots = append(roots, filepath.Join(base, rel))
	}
	return roots
}

// toolchainStateRoots are state directories a toolchain writes on every run
// and tolerates losing. Go's local telemetry counters live under the user
// config directory, outside every cache convention; without this root each
// confined go invocation reports a refusal.
func toolchainStateRoots() []string {
	dir, err := os.UserConfigDir()
	if err != nil || dir == "" {
		return nil
	}
	return []string{filepath.Join(dir, "go", "telemetry")}
}

// standardCacheDataRoots composes platform conventions and shared write authority.
func standardCacheDataRoots() []string {
	home, _ := os.UserHomeDir()
	candidates := platformCacheDataRoots(home)
	for _, rel := range packageCacheHomeRelRoots {
		candidates = append(candidates, packageCacheHomePath(home, rel))
	}
	candidates = append(candidates, toolchainStateRoots()...)
	candidates = append(candidates, environmentWriteRoots()...)
	roots := []string{}
	for _, candidate := range candidates {
		if strings.TrimSpace(candidate) != "" {
			roots = append(roots, candidate)
		}
	}
	return roots
}

func packageCacheHomePath(home, relative string) string {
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
	roots = append(roots, platformPackageCacheDataRoots(home)...)
	roots = append(roots, layout.Cache...)
	roots = append(roots, layout.State...)
	for _, rel := range packageCacheHomeRelRoots {
		roots = append(roots, packageCacheHomePath(home, rel))
	}
	if userCache := strings.TrimSpace(platformUserCache()); filepath.IsAbs(userCache) {
		roots = append(roots, userCache)
	}
	roots = append(roots, toolchainStateRoots()...)
	roots = append(roots, environmentWriteRoots()...)
	return roots
}
