package tools

import (
	"slices"
	"sort"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// OutsideWriteRoot pairs a granted folder (or exact file) with its excluded subtrees.
type OutsideWriteRoot struct {
	Path      string
	Omit      []string
	ExactFile bool
	Explicit  bool
}

type outsideWriteCandidate struct {
	path      string
	exactFile bool
	explicit  bool
}

// OutsideWriteRoots keeps non-overlapping recordable folders and explicit
// exact-file targets within the confinement profile, session scratch included,
// using the single confine.OutsideRecordingPolicy.
//
// When this invocation declared ExplicitWriteTargets, inherited unrelated
// GrantedWriteRoots do not widen observation beyond those explicit targets
// (and session scratch). When ExplicitWriteTargets is empty, StandingWriteRoots
// (retained from prior calls or reviewed parents) never select a folder for
// observation — for either ordinary or user-data folders — while session
// scratch and programmatic action-scoped roots remain observed. A grant of a
// whole shared temp location is returned in unobserved instead of being
// compared.
func (tc ToolContext) OutsideWriteRoots() (roots []OutsideWriteRoot, unobserved []string) {
	if tc.Source.OutsideRoot.ID == "" {
		return nil, nil
	}
	attached := make([]string, 0, len(tc.Source.Roots))
	for _, root := range tc.Source.Roots {
		attached = append(attached, root.Path)
	}
	profile, err := confine.WriteRootsForBoundary(attached, tc.Files.GrantedWriteRoots, tc.Host.SessionScratchDir)
	if err != nil {
		return nil, nil
	}
	if tc.Host.SessionScratchDir != "" {
		profile = append(profile, tc.Host.SessionScratchDir)
	}
	policy := tc.OutsideRecordingPolicy()
	byPath := map[string]outsideWriteCandidate{}

	if len(tc.Files.ExplicitWriteTargets) > 0 {
		for _, target := range tc.Files.ExplicitWriteTargets {
			decision := policy.Decide(target.Path, true)
			if decision.Reason == confine.OutsideRecordingExcludedSharedTemp {
				if !slices.Contains(unobserved, decision.Canonical) {
					unobserved = append(unobserved, decision.Canonical)
				}
				continue
			}
			if !decision.Allowed {
				continue
			}
			if !tc.explicitTargetAuthorized(decision.Canonical, target.ExactFile, profile) {
				continue
			}
			if _, exists := byPath[decision.Canonical]; !exists {
				byPath[decision.Canonical] = outsideWriteCandidate{path: decision.Canonical, exactFile: target.ExactFile, explicit: true}
			}
		}
		if tc.Host.SessionScratchDir != "" {
			if decision := policy.Decide(tc.Host.SessionScratchDir, false); decision.Allowed {
				byPath[decision.Canonical] = outsideWriteCandidate{path: decision.Canonical, exactFile: false}
			}
		}
	} else {
		standing := make([]string, 0, len(tc.Files.StandingWriteRoots))
		for _, root := range tc.Files.StandingWriteRoots {
			if canonical := fspath.CanonicalPath(root); canonical != "" {
				standing = append(standing, canonical)
			}
		}
		scratchCanonical := ""
		if tc.Host.SessionScratchDir != "" {
			scratchCanonical = fspath.CanonicalPath(tc.Host.SessionScratchDir)
		}
		for _, root := range profile {
			decision := policy.Decide(root, false)
			if decision.Reason == confine.OutsideRecordingExcludedSharedTemp {
				if !slices.Contains(unobserved, decision.Canonical) {
					unobserved = append(unobserved, decision.Canonical)
				}
				continue
			}
			if !decision.Allowed {
				continue
			}
			if scratchCanonical != "" && confine.PathEqual(decision.Canonical, scratchCanonical) {
				byPath[decision.Canonical] = outsideWriteCandidate{path: decision.Canonical, exactFile: false}
				continue
			}
			if slices.ContainsFunc(standing, func(s string) bool { return confine.PathEqual(decision.Canonical, s) }) {
				continue
			}
			byPath[decision.Canonical] = outsideWriteCandidate{path: decision.Canonical, exactFile: false}
		}
	}

	candidates := make([]outsideWriteCandidate, 0, len(byPath))
	for _, c := range byPath {
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].path < candidates[j].path })
	sort.Strings(unobserved)

	for _, cand := range candidates {
		if slices.ContainsFunc(roots, func(kept OutsideWriteRoot) bool { return outsideRootCovers(kept, cand.path) }) {
			continue
		}
		root := OutsideWriteRoot{Path: cand.path, ExactFile: cand.exactFile, Explicit: cand.explicit}
		if !cand.exactFile {
			root.Omit = policy.OmissionsFor(cand.path)
		}
		roots = append(roots, root)
	}
	return roots, unobserved
}

// explicitTargetAuthorized ensures a declaration never widens authority: the
// target must already be writable within the boundary profile or an active
// exact-file write grant on this invocation.
func (tc ToolContext) explicitTargetAuthorized(canonical string, exactFile bool, profile []string) bool {
	if confine.PathWithinRoots(canonical, profile) {
		return true
	}
	if !exactFile {
		return false
	}
	for _, grant := range tc.Files.ApprovedFileAccess {
		if grant.Access.Permits(pathgrant.AccessWrite) && confine.PathEqual(canonical, fspath.CanonicalPath(grant.Path)) {
			return true
		}
	}
	for _, grant := range tc.Files.PathGrants {
		if grant.Access.Permits(pathgrant.AccessWrite) && confine.PathEqual(canonical, fspath.CanonicalPath(grant.Path)) {
			return true
		}
	}
	return false
}

// outsideRootCovers reports whether kept already observes path without omitting it.
func outsideRootCovers(kept OutsideWriteRoot, path string) bool {
	if kept.ExactFile {
		return confine.PathEqual(path, kept.Path)
	}
	if !confine.PathAtOrUnder(path, kept.Path) {
		return false
	}
	for _, omit := range kept.Omit {
		if confine.PathAtOrUnder(path, omit) {
			return false
		}
	}
	return true
}
