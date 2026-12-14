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

// OutsideRecordingPolicy is the single host decision point for outside-project
// source recording and directory observation omissions. It composes authoritative
// security catalogs, control-plane roots, and shared platform cache/state roots
// without duplicating store definitions, and fails closed uniformly when the
// protected-path provider is not loaded.

// OutsideRecordingReason explains why OutsideRecordingPolicy admitted or
// excluded a candidate outside path.
type OutsideRecordingReason string

const (
	OutsideRecordingAllowed               OutsideRecordingReason = "allowed"
	OutsideRecordingExcludedInvalid       OutsideRecordingReason = "invalid"
	OutsideRecordingExcludedContextRoot   OutsideRecordingReason = "context_root"
	OutsideRecordingExcludedProtected     OutsideRecordingReason = "protected"
	OutsideRecordingExcludedSharedTemp    OutsideRecordingReason = "shared_temp"
	OutsideRecordingExcludedPolicyMissing OutsideRecordingReason = "policy_missing"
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

// NewOutsideRecordingPolicy captures all authoritative policy sources and
// platform definitions once for an outside-recording decision or window pass.
func NewOutsideRecordingPolicy(in OutsideRecordingInputs) OutsideRecordingPolicy {
	home, _ := os.UserHomeDir()
	layout := platformRoots(home)
	policyPaths, policyLoaded := ProtectedPolicyPaths()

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
	protected = append(protected, platformPackageCacheDataRoots(home)...)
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
		sharedTemps:    canonicalAbsolutePaths(HostTemporaryLocations()),
		policyLoaded:   policyLoaded,
	}
}

// Decide evaluates whether path may be recorded in the outside namespace.
// Protection decisions are location-independent and fail closed uniformly when
// the authoritative protection provider is not loaded.
func (p OutsideRecordingPolicy) Decide(path string) OutsideRecordingDecision {
	canonical := canonicalAbsolutePath(path)
	if canonical == "" {
		return OutsideRecordingDecision{Reason: OutsideRecordingExcludedInvalid}
	}
	if !p.policyLoaded {
		return OutsideRecordingDecision{Canonical: canonical, Reason: OutsideRecordingExcludedPolicyMissing}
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
