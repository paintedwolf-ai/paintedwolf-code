package confine

// Outside-recording policy map (single source of truth):
//
// Policy sources:
//   - Invocation targets: tools.ToolContext.Files.ExplicitWriteTargets
//     (captured by toolexecution.Boundary.preflightWriteRoot and
//     ReviewRedirectRoot; inherited by child steps in
//     toolexecution.freshProgramOwnerContext; cleared per invocation in
//     tools.ToolContext.BeginInvocation).
//   - Security catalogs & floors: sensitivepath.Catalog.ProtectedPaths
//     (ask-triggers/paths.yaml protected: true entries, already expanded by
//     sensitivepath.Load), KeyMaterialWritePaths, KeyMaterialReadDenyPaths,
//     CredentialStorePaths, and configuredReadDenyRoots (LYCAON_SANDBOX_DENY_READ).
//   - Host configuration: controlPlaneReadDenyRootsResolved (configdir.Root +
//     placement folders) and context-owned roots (Source.Roots,
//     WorkerBranchRoot, SessionOutputDir, HostDataDir,
//     ProgramTempUnder(SessionScratchDir)).
//   - Platform definitions: platformRoots (package_cache_roots*.go),
//     packageCacheHomeRelRoots, packageCacheDataRelRoots, toolchainStateRoots,
//     environmentWriteRoots, platformUserCache, and HostTemporaryLocations.
//
// Recording decision:
//   - confine.OutsideObservationProtectedRoots / ProtectedObservationRoots /
//     PathOutsideObservationRestricted / IsStrictUserDataDescendant
//   - tools.ToolContext.OutsideWriteRoots and RecordedWriteLocation
//
// Consumers:
//   - Native mutations & host redirects (tools/native/source_mutation_record.go)
//   - Command windows & late joins (tools/native/command/command_window.go,
//     program_window.go, sourceledger/commandwindow_outside.go)
//   - Outside snapshot scope (sourcescope.Provider.Outside)
//   - Exact-file & absent-directory settlement (sourceledger/commandwindow_outside_exact.go)

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
)

// protectedObservationPathsSource supplies already-expanded catalog-declared
// protected path prefixes (from sensitivepath.Catalog.ProtectedPaths) for
// outside observation exclusion without altering write-floor authorization.
var protectedObservationPathsSource atomic.Pointer[func() []string]

// SetProtectedObservationPathsSource installs the authoritative protected
// observation paths provider and returns the one it replaced.
func SetProtectedObservationPathsSource(fn func() []string) (previous func() []string) {
	var next *func() []string
	if fn != nil {
		next = &fn
	}
	if old := protectedObservationPathsSource.Swap(next); old != nil {
		return *old
	}
	return nil
}

// ProtectedPolicyPaths returns canonical protected path prefixes from the
// authoritative sensitivepath catalog provider, along with whether the provider
// is installed. Entries are consumed already-expanded from the catalog without
// independent re-expansion.
func ProtectedPolicyPaths() ([]string, bool) {
	fn := protectedObservationPathsSource.Load()
	if fn == nil {
		return nil, false
	}
	return canonicalAbsolutePaths((*fn)()), true
}

// UserDataRoots returns the canonical user data directories from the single
// platformRoots definition for the current OS and environment.
func UserDataRoots() []string {
	home, _ := os.UserHomeDir()
	return canonicalAbsolutePaths(platformRoots(home).Data)
}

// DataPackageStoreRoots returns canonical package-store directories under user
// data roots on all platforms, derived from packageCacheDataRelRoots.
func DataPackageStoreRoots() []string {
	var raw []string
	for _, dataRoot := range UserDataRoots() {
		for _, rel := range packageCacheDataRelRoots {
			raw = append(raw, filepath.Join(dataRoot, rel))
		}
	}
	return canonicalAbsolutePaths(raw)
}

// OutsideObservationProtectedRoots returns the authoritative sensitive and
// package-store roots excluded from outside observation snapshots and
// settlement. Built once per outside observation scope; does not alter
// attached-project PathObservationRestricted behavior.
func OutsideObservationProtectedRoots() []string {
	var raw []string
	raw = append(raw, controlPlaneReadDenyRootsResolved()...)
	raw = append(raw, KeyMaterialWritePaths()...)
	raw = append(raw, KeyMaterialReadDenyPaths()...)
	raw = append(raw, CredentialStorePaths()...)
	if policyPaths, ok := ProtectedPolicyPaths(); ok {
		raw = append(raw, policyPaths...)
	}
	if !secretReadDenyDisabled() {
		raw = append(raw, configuredReadDenyRoots()...)
	}
	raw = append(raw, DataPackageStoreRoots()...)
	return canonicalAbsolutePaths(raw)
}

// PathOutsideObservationRestricted reports whether path resolves at or under
// any root in protectedRoots (or OutsideObservationProtectedRoots when nil).
func PathOutsideObservationRestricted(path string, protectedRoots []string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	canonical := fspath.CanonicalPath(path)
	if canonical == "" {
		return false
	}
	if protectedRoots == nil {
		protectedRoots = OutsideObservationProtectedRoots()
	}
	if underAny(canonical, resolveEach(agentWorkspaceRootsUnderControlPlane())) {
		// Preserve session scratch / worker workspace carve-outs inside control plane.
		policyPaths, _ := ProtectedPolicyPaths()
		return underConfiguredReadDeny(canonical) ||
			underAny(canonical, KeyMaterialWritePaths()) ||
			underAny(canonical, KeyMaterialReadDenyPaths()) ||
			underAny(canonical, CredentialStorePaths()) ||
			underAny(canonical, policyPaths) ||
			underAny(canonical, DataPackageStoreRoots())
	}
	return underAny(canonical, protectedRoots)
}

// nonTempProtectedObservationRoots composes all authoritative non-temp
// exclusions for explicit outside targets from OutsideObservationProtectedRoots
// and the single platformRoots / cache / toolchain state definitions.
func nonTempProtectedObservationRoots() []string {
	raw := OutsideObservationProtectedRoots()
	home, _ := os.UserHomeDir()
	layout := platformRoots(home)
	raw = append(raw, layout.Cache...)
	raw = append(raw, layout.State...)
	for _, rel := range packageCacheHomeRelRoots {
		raw = append(raw, packageCacheHomePath(home, rel))
	}
	if userCache := strings.TrimSpace(platformUserCache()); filepath.IsAbs(userCache) {
		raw = append(raw, userCache)
	}
	raw = append(raw, toolchainStateRoots()...)
	raw = append(raw, environmentWriteRoots()...)
	return canonicalAbsolutePaths(raw)
}

// ProtectedObservationRoots returns all authoritative protected and
// always-unrecordable roots excluded even inside an explicit outside target.
func ProtectedObservationRoots() []string {
	raw := nonTempProtectedObservationRoots()
	raw = append(raw, HostTemporaryLocations()...)
	return canonicalAbsolutePaths(raw)
}

// IsStrictUserDataDescendant reports whether path resolves strictly inside a
// UserDataRoots directory without colliding with or resolving into any
// authoritative protected, credential, cache, state, or shared-temp root.
// Fails closed when the authoritative protected-paths policy is unavailable.
func IsStrictUserDataDescendant(path string) bool {
	if _, policyLoaded := ProtectedPolicyPaths(); !policyLoaded {
		return false
	}
	if !filepath.IsAbs(path) {
		return false
	}
	canonical := fspath.CanonicalPath(path)
	if canonical == "" {
		return false
	}
	nonTempProtected := nonTempProtectedObservationRoots()
	if underAny(canonical, nonTempProtected) {
		return false
	}
	temps := HostTemporaryLocations()
	if slices.ContainsFunc(temps, func(temp string) bool { return PathEqual(canonical, temp) }) {
		return false
	}
	for _, dataRoot := range UserDataRoots() {
		if underAny(dataRoot, nonTempProtected) {
			continue
		}
		if slices.ContainsFunc(temps, func(temp string) bool { return PathEqual(dataRoot, temp) }) {
			continue
		}
		if PathStrictlyUnder(canonical, dataRoot) {
			return true
		}
	}
	return false
}

func canonicalAbsolutePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" || !filepath.IsAbs(p) {
			continue
		}
		canonical := fspath.CanonicalPath(p)
		if canonical == "" {
			continue
		}
		canonical = filepath.Clean(canonical)
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	sort.Strings(out)
	return out
}
