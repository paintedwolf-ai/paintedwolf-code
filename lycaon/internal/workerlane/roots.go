package workerlane

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
)

// SameRootSet reports whether a and b describe the same non-outside workspace
// folders (comparing canonicalized paths per root ID). When they differ, it
// returns the first differing pair (fromA, fromB).
func SameRootSet(a, b []projectroot.RootRef) (bool, projectroot.RootRef, projectroot.RootRef) {
	mapOf := func(roots []projectroot.RootRef) map[string]projectroot.RootRef {
		out := make(map[string]projectroot.RootRef, len(roots))
		for _, r := range roots {
			id := strings.TrimSpace(r.ID)
			if r.Outside || id == "" || strings.TrimSpace(r.Path) == "" {
				continue
			}
			out[id] = r
		}
		return out
	}
	ma, mb := mapOf(a), mapOf(b)
	for _, ra := range a {
		id := strings.TrimSpace(ra.ID)
		if ra.Outside || id == "" || strings.TrimSpace(ra.Path) == "" {
			continue
		}
		rb, ok := mb[id]
		if !ok || CanonicalRootPath(ra.Path) != CanonicalRootPath(rb.Path) {
			return false, ra, rb
		}
	}
	for _, rb := range b {
		id := strings.TrimSpace(rb.ID)
		if rb.Outside || id == "" || strings.TrimSpace(rb.Path) == "" {
			continue
		}
		if _, ok := ma[id]; !ok {
			return false, projectroot.RootRef{}, rb
		}
	}
	return true, projectroot.RootRef{}, projectroot.RootRef{}
}

// LaneMatchesRoots compares a lane branch's recorded folders against requested.
// An error reading the lane's recorded folders is returned to the caller.
func LaneMatchesRoots(branchRoot string, requested []projectroot.RootRef) (bool, []projectroot.RootRef, error) {
	if len(requested) == 0 || strings.TrimSpace(branchRoot) == "" {
		return true, nil, nil
	}
	laneRoots, err := workspace.LoadBranchRoots(branchRoot)
	if err != nil {
		return false, nil, fmt.Errorf("read lane workspace folders for %q: %w", branchRoot, err)
	}
	if len(laneRoots) == 0 {
		return false, nil, fmt.Errorf("lane %q recorded no workspace folders", branchRoot)
	}
	matched, _, _ := SameRootSet(laneRoots, requested)
	return matched, laneRoots, nil
}

// RootLabel returns a human-readable label for a workspace root.
func RootLabel(r projectroot.RootRef) string {
	if label := strings.TrimSpace(r.Label); label != "" {
		return label
	}
	if id := strings.TrimSpace(r.ID); id != "" {
		return id
	}
	if p := strings.TrimSpace(r.Path); p != "" {
		return filepath.Base(filepath.Clean(p))
	}
	return ""
}

// FirstNonOutsideRoot returns the cleaned path and label of the first
// non-outside root with a non-empty path.
func FirstNonOutsideRoot(roots []projectroot.RootRef) (path, label string) {
	for _, r := range roots {
		if r.Outside || strings.TrimSpace(r.Path) == "" {
			continue
		}
		return filepath.Clean(strings.TrimSpace(r.Path)), RootLabel(r)
	}
	return "", ""
}

// CanonicalRootPath cleans and symlink-resolves a root path when possible.
func CanonicalRootPath(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func workspaceMismatchForFacts(laneRoots, requested []projectroot.RootRef, facts Facts) *WorkspaceMismatchError {
	_, diffLane, diffReq := SameRootSet(laneRoots, requested)
	lanePath, laneLabel := FirstNonOutsideRoot(laneRoots)
	if strings.TrimSpace(diffLane.Path) != "" {
		lanePath = filepath.Clean(strings.TrimSpace(diffLane.Path))
		laneLabel = RootLabel(diffLane)
	}
	reqPath, _ := FirstNonOutsideRoot(requested)
	if strings.TrimSpace(diffReq.Path) != "" {
		reqPath = filepath.Clean(strings.TrimSpace(diffReq.Path))
	}
	baseID := ""
	if facts.HasUnlandedBase() {
		baseID = facts.BaseResultID
	}
	return &WorkspaceMismatchError{
		LanePath:      lanePath,
		LaneLabel:     laneLabel,
		RequestedPath: reqPath,
		BaseResultID:  baseID,
	}
}

func workspaceMismatchForReadErr(branchRoot string, requested []projectroot.RootRef, err error) *WorkspaceMismatchError {
	reqPath, _ := FirstNonOutsideRoot(requested)
	return &WorkspaceMismatchError{
		LanePath:      branchRoot,
		RequestedPath: reqPath,
		Err:           err,
	}
}
