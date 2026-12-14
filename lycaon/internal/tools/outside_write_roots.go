package tools

import (
	"path/filepath"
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
}

type outsideWriteCandidate struct {
	path      string
	exactFile bool
}

// OutsideWriteRoots keeps non-overlapping recordable folders and explicit
// exact-file targets within the confinement profile, session scratch included.
// Hard-protected roots are excluded before ordinary or user-data classification.
// When this invocation declared ExplicitWriteTargets, inherited unrelated
// GrantedWriteRoots do not widen observation beyond those explicit targets
// (and session scratch). A grant of a whole shared temp location is never
// compared; it is returned in unobserved instead.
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
	temps := confine.HostTemporaryLocations()
	outsideProtected := confine.OutsideObservationProtectedRoots()
	byPath := map[string]outsideWriteCandidate{}

	if len(tc.Files.ExplicitWriteTargets) > 0 {
		for canonical, target := range tc.explicitTargetIndex(profile, temps, outsideProtected) {
			byPath[canonical] = outsideWriteCandidate{path: canonical, exactFile: target.ExactFile}
		}
		if tc.Host.SessionScratchDir != "" {
			if scratch := fspath.CanonicalPath(tc.Host.SessionScratchDir); scratch != "" && !confine.PathOutsideObservationRestricted(scratch, outsideProtected) {
				scratch = filepath.Clean(scratch)
				byPath[scratch] = outsideWriteCandidate{path: scratch, exactFile: false}
			}
		}
	} else {
		for _, root := range profile {
			canonical := fspath.CanonicalPath(root)
			if canonical == "" {
				continue
			}
			canonical = filepath.Clean(canonical)
			if confine.PathOutsideObservationRestricted(canonical, outsideProtected) {
				continue
			}
			if _, _, ok := tc.outsideLocation(canonical); !ok {
				continue
			}
			if slices.ContainsFunc(temps, func(temp string) bool { return confine.PathEqual(canonical, temp) }) {
				if !slices.Contains(unobserved, canonical) {
					unobserved = append(unobserved, canonical)
				}
				continue
			}
			byPath[canonical] = outsideWriteCandidate{path: canonical, exactFile: false}
		}
	}

	candidates := make([]outsideWriteCandidate, 0, len(byPath))
	for _, c := range byPath {
		candidates = append(candidates, c)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].path < candidates[j].path })
	sort.Strings(unobserved)

	unrecorded := append(append(tc.unrecordedRoots(), temps...), confine.ProtectedObservationRoots()...)
	for _, cand := range candidates {
		if slices.ContainsFunc(roots, func(kept OutsideWriteRoot) bool { return outsideRootCovers(kept, cand.path) }) {
			continue
		}
		root := OutsideWriteRoot{Path: cand.path, ExactFile: cand.exactFile}
		if !cand.exactFile {
			for _, folder := range unrecorded {
				canonical := fspath.CanonicalPath(folder)
				if canonical != "" && !confine.PathEqual(canonical, cand.path) && confine.PathAtOrUnder(canonical, cand.path) && !slices.Contains(root.Omit, canonical) {
					root.Omit = append(root.Omit, canonical)
				}
			}
			sort.Strings(root.Omit)
		}
		roots = append(roots, root)
	}
	return roots, unobserved
}

func (tc ToolContext) explicitTargetIndex(profile, temps, outsideProtected []string) map[string]ExplicitWriteTarget {
	if len(tc.Files.ExplicitWriteTargets) == 0 {
		return nil
	}
	out := make(map[string]ExplicitWriteTarget, len(tc.Files.ExplicitWriteTargets))
	for _, target := range tc.Files.ExplicitWriteTargets {
		canonical := fspath.CanonicalPath(target.Path)
		if canonical == "" {
			continue
		}
		canonical = filepath.Clean(canonical)
		if confine.PathOutsideObservationRestricted(canonical, outsideProtected) {
			continue
		}
		if !tc.explicitTargetAuthorized(canonical, target.ExactFile, profile) {
			continue
		}
		if slices.ContainsFunc(temps, func(temp string) bool { return confine.PathEqual(canonical, temp) }) {
			continue
		}
		if tc.underContextUnrecordedRoot(canonical) {
			continue
		}
		_, _, ordinary := tc.outsideLocation(canonical)
		if !ordinary && !confine.IsStrictUserDataDescendant(canonical) {
			continue
		}
		if _, exists := out[canonical]; exists {
			continue
		}
		out[canonical] = ExplicitWriteTarget{Path: canonical, ExactFile: target.ExactFile}
	}
	return out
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
