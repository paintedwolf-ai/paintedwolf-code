package confine

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/fspath"
)

// platformRootLayout declares platform user cache, state, and data roots once
// per OS so confinement defaults and outside-observation exclusions share one
// authoritative definition without altering OS write permissions.
type platformRootLayout struct {
	Cache []string
	State []string
	Data  []string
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

// packageCacheDataRelRoots are package stores below the user data directory.
// Shared between Linux default write roots and cross-platform observation exclusions.
var packageCacheDataRelRoots = []string{
	"pnpm/store",
	"NuGet/http-cache",
	"NuGet/plugin-cache",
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
//     placement folders) and per-invocation context roots (Source.Roots,
//     WorkerBranchRoot, SessionOutputDir, HostDataDir, SessionScratchDir,
//     ProgramTempUnder(SessionScratchDir)).
//   - Platform definitions: platformRoots (package_cache_roots*.go),
//     packageCacheHomeRelRoots, packageCacheDataRelRoots, toolchainStateRoots,
//     environmentWriteRoots, platformUserCache, and HostTemporaryLocations.
//
// Recording decision (single decision point):
//   - confine.NewOutsideRecordingPolicy(OutsideRecordingInputs)
//   - OutsideRecordingPolicy.Decide(path, explicit) -> OutsideRecordingDecision
//   - OutsideRecordingPolicy.OmissionsFor(root) -> []string
//
// Consumers:
//   - tools.ToolContext.OutsideWriteRoots and RecordedWriteLocation
//   - Native mutations & host redirects (tools/native/source_mutation_record.go)
//   - Command windows & late joins (tools/native/command/command_window.go,
//     program_window.go, sourceledger/commandwindow_outside.go)
//   - Outside snapshot scope (sourcescope.Provider.Outside)
//   - Exact-file & absent-directory settlement (sourceledger/commandwindow_outside_exact.go)

// OutsideRecordingReason explains why OutsideRecordingPolicy admitted or
// excluded a candidate outside path.
type OutsideRecordingReason string

const (
	OutsideRecordingAllowed                 OutsideRecordingReason = "allowed"
	OutsideRecordingExcludedInvalid         OutsideRecordingReason = "invalid"
	OutsideRecordingExcludedContextRoot     OutsideRecordingReason = "context_root"
	OutsideRecordingExcludedProtected       OutsideRecordingReason = "protected"
	OutsideRecordingExcludedSharedTemp      OutsideRecordingReason = "shared_temp"
	OutsideRecordingExcludedDataRoot        OutsideRecordingReason = "data_root"
	OutsideRecordingExcludedDataNotExplicit OutsideRecordingReason = "data_not_explicit"
	OutsideRecordingExcludedPolicyMissing   OutsideRecordingReason = "policy_missing"
)

// OutsideRecordingDecision is the structured outcome of OutsideRecordingPolicy.Decide.
type OutsideRecordingDecision struct {
	Allowed   bool
	Canonical string
	Reason    OutsideRecordingReason
}

// OutsideRecordingInputs carries per-invocation host context for constructing
// an OutsideRecordingPolicy once per operation.
type OutsideRecordingInputs struct {
	SessionScratch   string
	UnrecordedExtras []string
}

// OutsideRecordingPolicy is the single host recording decision for outside
// paths, constructed once from authoritative policy sources and host context.
type OutsideRecordingPolicy struct {
	sessionScratch string
	contextRoots   []string
	controlPlane   []string
	workspaces     []string
	protected      []string
	dataRoots      []string
	sharedTemps    []string
	policyLoaded   bool
}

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
// is installed. Entries are consumed already-expanded without re-expansion.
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

// NewOutsideRecordingPolicy captures all authoritative policy sources and
// platform definitions once for an outside-recording decision or window pass.
func NewOutsideRecordingPolicy(in OutsideRecordingInputs) OutsideRecordingPolicy {
	home, _ := os.UserHomeDir()
	layout := platformRoots(home)
	policyPaths, policyLoaded := ProtectedPolicyPaths()
	dataRoots := canonicalAbsolutePaths(layout.Data)

	var protected []string
	protected = append(protected, KeyMaterialWritePaths()...)
	protected = append(protected, KeyMaterialReadDenyPaths()...)
	protected = append(protected, CredentialStorePaths()...)
	if policyLoaded {
		protected = append(protected, policyPaths...)
	}
	if !secretReadDenyDisabled() {
		protected = append(protected, configuredReadDenyRoots()...)
	}
	for _, dataRoot := range dataRoots {
		for _, rel := range packageCacheDataRelRoots {
			protected = append(protected, filepath.Join(dataRoot, rel))
		}
	}
	protected = append(protected, layout.Cache...)
	protected = append(protected, layout.State...)
	for _, rel := range packageCacheHomeRelRoots {
		protected = append(protected, packageCacheHomePath(home, rel))
	}
	if userCache := strings.TrimSpace(platformUserCache()); filepath.IsAbs(userCache) {
		protected = append(protected, userCache)
	}
	protected = append(protected, toolchainStateRoots()...)
	protected = append(protected, environmentWriteRoots()...)

	return OutsideRecordingPolicy{
		sessionScratch: canonicalAbsolutePath(in.SessionScratch),
		contextRoots:   canonicalAbsolutePaths(in.UnrecordedExtras),
		controlPlane:   canonicalAbsolutePaths(controlPlaneReadDenyRootsResolved()),
		workspaces:     canonicalAbsolutePaths(agentWorkspaceRootsUnderControlPlane()),
		protected:      canonicalAbsolutePaths(protected),
		dataRoots:      dataRoots,
		sharedTemps:    canonicalAbsolutePaths(HostTemporaryLocations()),
		policyLoaded:   policyLoaded,
	}
}

// Decide evaluates whether path may be recorded in the outside namespace.
func (p OutsideRecordingPolicy) Decide(path string, explicit bool) OutsideRecordingDecision {
	canonical := canonicalAbsolutePath(path)
	if canonical == "" {
		return OutsideRecordingDecision{Reason: OutsideRecordingExcludedInvalid}
	}
	if underAny(canonical, p.contextRoots) {
		return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedContextRoot}
	}
	if p.isHardProtected(canonical) {
		return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedProtected}
	}
	if p.isSharedTemp(canonical) {
		return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedSharedTemp}
	}
	for _, dataRoot := range p.dataRoots {
		if PathEqual(canonical, dataRoot) {
			return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedDataRoot}
		}
	}
	inDataRoot := false
	for _, dataRoot := range p.dataRoots {
		if !PathStrictlyUnder(canonical, dataRoot) {
			continue
		}
		inDataRoot = true
		if p.isHardProtected(dataRoot) || p.isSharedTemp(dataRoot) {
			return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedProtected}
		}
	}
	if inDataRoot {
		if !p.policyLoaded {
			return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedPolicyMissing}
		}
		if !explicit {
			return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedDataNotExplicit}
		}
		return OutsideRecordingDecision{Allowed: true, Canonical: canonical, Reason: OutsideRecordingAllowed}
	}
	return OutsideRecordingDecision{Allowed: true, Canonical: canonical, Reason: OutsideRecordingAllowed}
}

// OmissionsFor returns canonical strict descendants of root that must be
// omitted during outside directory observation.
func (p OutsideRecordingPolicy) OmissionsFor(root string) []string {
	canonicalRoot := canonicalAbsolutePath(root)
	if canonicalRoot == "" {
		return nil
	}
	inScratch := p.sessionScratch != "" && PathAtOrUnder(canonicalRoot, p.sessionScratch)
	var raw []string
	addIfStrictChild := func(candidates []string) {
		for _, folder := range candidates {
			if folder != "" && !PathEqual(folder, canonicalRoot) && PathAtOrUnder(folder, canonicalRoot) {
				raw = append(raw, folder)
			}
		}
	}
	addIfStrictChild(p.contextRoots)
	if !inScratch {
		addIfStrictChild(p.controlPlane)
	}
	addIfStrictChild(p.protected)
	addIfStrictChild(p.dataRoots)
	addIfStrictChild(p.sharedTemps)
	return canonicalAbsolutePaths(raw)
}

func (p OutsideRecordingPolicy) isControlPlaneRestricted(canonical string) bool {
	if !underAny(canonical, p.controlPlane) {
		return false
	}
	if p.sessionScratch != "" && PathAtOrUnder(canonical, p.sessionScratch) {
		return false
	}
	if underAny(canonical, p.workspaces) {
		return false
	}
	return true
}

func (p OutsideRecordingPolicy) isHardProtected(canonical string) bool {
	return p.isControlPlaneRestricted(canonical) || underAny(canonical, p.protected)
}

func (p OutsideRecordingPolicy) isSharedTemp(canonical string) bool {
	return slices.ContainsFunc(p.sharedTemps, func(temp string) bool { return PathEqual(canonical, temp) })
}

func canonicalAbsolutePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" || !filepath.IsAbs(p) {
		return ""
	}
	canonical := fspath.CanonicalPath(p)
	if canonical == "" {
		return ""
	}
	return filepath.Clean(canonical)
}

func canonicalAbsolutePaths(paths []string) []string {
	seen := make(map[string]struct{}, len(paths))
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		canonical := canonicalAbsolutePath(p)
		if canonical == "" {
			continue
		}
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
	}
	sort.Strings(out)
	return out
}
