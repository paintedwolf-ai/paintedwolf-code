package sourcescope

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
)

// OutsideRecordingPolicy is the single host decision point for outside-project
// source recording and directory observation omissions. It composes authoritative
// security catalogs with confinement control-plane, platform, and floor facts
// from internal/confine, and fails closed uniformly when the protected-path
// provider is unavailable.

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

// OutsideRecordingPolicy evaluates outside recording eligibility and directory
// observation omissions from authoritative confinement and catalog sources.
type OutsideRecordingPolicy struct {
	sessionScratch string
	contextRoots   []string
	controlPlane   confine.ControlPlane
	protected      []string
	sharedTemps    []string
	policyLoaded   bool
}

type protectedObservationPathsRegistration struct {
	fn func() []string
}

var protectedObservationPathsSource atomic.Pointer[protectedObservationPathsRegistration]

// RegisterProtectedObservationPathsSource installs fn (or nil to fail closed
// when the catalog is unavailable) and returns a release callback that clears
// only this registration without disrupting a newer live owner.
func RegisterProtectedObservationPathsSource(fn func() []string) func(context.Context) error {
	var reg *protectedObservationPathsRegistration
	if fn != nil {
		reg = &protectedObservationPathsRegistration{fn: fn}
	}
	protectedObservationPathsSource.Store(reg)
	return func(context.Context) error {
		if reg != nil {
			protectedObservationPathsSource.CompareAndSwap(reg, nil)
		}
		return nil
	}
}

func protectedPolicyPaths() ([]string, bool) {
	reg := protectedObservationPathsSource.Load()
	if reg == nil {
		return nil, false
	}
	return canonicalAbsolutePaths(reg.fn()), true
}

// NewOutsideRecordingPolicy captures all authoritative policy sources and
// confinement definitions once for an outside-recording decision or window pass.
func NewOutsideRecordingPolicy(in OutsideRecordingInputs) OutsideRecordingPolicy {
	policyPaths, policyLoaded := protectedPolicyPaths()
	protected := confine.OutsideObservationExcludedRoots()
	if policyLoaded {
		protected = append(protected, policyPaths...)
	}

	return OutsideRecordingPolicy{
		sessionScratch: canonicalAbsolutePath(in.SessionScratch),
		contextRoots:   canonicalAbsolutePaths(in.UnrecordedExtras),
		controlPlane:   confine.CurrentControlPlane(),
		protected:      canonicalAbsolutePaths(protected),
		sharedTemps:    canonicalAbsolutePaths(confine.HostTemporaryLocations()),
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
	if pathUnderAny(canonical, p.contextRoots) {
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
	inScratch := p.sessionScratch != "" && confine.PathAtOrUnder(canonicalRoot, p.sessionScratch)
	var raw []string
	addIfStrictChild := func(candidates []string) {
		for _, folder := range candidates {
			if folder != "" && !confine.PathEqual(folder, canonicalRoot) && confine.PathAtOrUnder(folder, canonicalRoot) {
				raw = append(raw, folder)
			}
		}
	}
	addIfStrictChild(p.contextRoots)
	if !inScratch {
		addIfStrictChild(p.controlPlane.Tops)
	}
	addIfStrictChild(p.protected)
	addIfStrictChild(p.sharedTemps)
	return canonicalAbsolutePaths(raw)
}

func (p OutsideRecordingPolicy) isControlPlaneRestricted(canonical string) bool {
	if p.sessionScratch != "" && confine.PathAtOrUnder(canonical, p.sessionScratch) {
		return false
	}
	return p.controlPlane.Contains(canonical)
}

func (p OutsideRecordingPolicy) isHardProtected(canonical string) bool {
	return p.isControlPlaneRestricted(canonical) || pathUnderAny(canonical, p.protected)
}

func (p OutsideRecordingPolicy) isSharedTemp(canonical string) bool {
	return slices.ContainsFunc(p.sharedTemps, func(temp string) bool { return confine.PathEqual(canonical, temp) })
}

func pathUnderAny(canonical string, roots []string) bool {
	return slices.ContainsFunc(roots, func(root string) bool {
		return root != "" && confine.PathAtOrUnder(canonical, root)
	})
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
