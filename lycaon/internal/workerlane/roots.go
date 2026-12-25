package workerlane

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workspace"
)

// SameRootSet reports whether a and b describe the same non-outside workspace
// folders (comparing canonicalized paths per root ID).
func SameRootSet(a, b []projectroot.RootRef) bool {
	mapOf := func(roots []projectroot.RootRef) map[string]string {
		out := make(map[string]string, len(roots))
		for _, r := range roots {
			if r.Outside || strings.TrimSpace(r.ID) == "" || strings.TrimSpace(r.Path) == "" {
				continue
			}
			out[strings.TrimSpace(r.ID)] = CanonicalRootPath(r.Path)
		}
		return out
	}
	ma, mb := mapOf(a), mapOf(b)
	if len(ma) != len(mb) {
		return false
	}
	for id, pa := range ma {
		if mb[id] != pa {
			return false
		}
	}
	return true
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
	return SameRootSet(laneRoots, requested), laneRoots, nil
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
	lanePath, laneLabel := FirstNonOutsideRoot(laneRoots)
	reqPath, _ := FirstNonOutsideRoot(requested)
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
