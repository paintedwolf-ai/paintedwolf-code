package workerlane

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
)

// SameRootSet reports whether a and b describe the same non-outside workspace
// folders (comparing canonicalized paths per root ID). When they differ, it
// returns the first differing pair in a, or a zero first root for additions only.
func SameRootSet(a, b []projectroot.RootRef) (bool, projectroot.RootRef, projectroot.RootRef) {
	mapOf := func(roots []projectroot.RootRef) map[string]projectroot.RootRef {
		out := make(map[string]projectroot.RootRef, len(roots))
		for _, r := range roots {
			id := r.ID
			if r.Outside || id == "" || r.Path == "" {
				continue
			}
			out[id] = r
		}
		return out
	}
	ma, mb := mapOf(a), mapOf(b)
	for _, ra := range a {
		id := ra.ID
		if ra.Outside || id == "" || ra.Path == "" {
			continue
		}
		rb, ok := mb[id]
		if !ok || canonicalRootPath(ra.Path) != canonicalRootPath(rb.Path) {
			return false, ra, rb
		}
	}
	for _, rb := range b {
		id := rb.ID
		if rb.Outside || id == "" || rb.Path == "" {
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
	if id := r.ID; id != "" {
		return id
	}
	if p := r.Path; p != "" {
		return filepath.Base(filepath.Clean(p))
	}
	return ""
}

// FirstNonOutsideRoot returns the cleaned path of the first non-outside root
// with a non-empty path.
func FirstNonOutsideRoot(roots []projectroot.RootRef) string {
	for _, r := range roots {
		if r.Outside || r.Path == "" {
			continue
		}
		return filepath.Clean(r.Path)
	}
	return ""
}

// canonicalRootPath cleans and symlink-resolves a root path when possible.
func canonicalRootPath(p string) string {
	clean := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	return clean
}

func workspaceMismatchForFacts(laneRoots, requested []projectroot.RootRef, facts Facts) *WorkspaceMismatchError {
	baseID := ""
	var mismatchErr error
	if facts.HasUnlandedBase() || facts.BaseState == BaseStateUnknown {
		baseID = facts.BaseResultID
	}
	if facts.BaseState == BaseStateUnknown && facts.BaseUnknownReason != "" {
		mismatchErr = fmt.Errorf("%w: %s", ErrStackedBaseUnavailable, facts.BaseUnknownReason)
	}
	mismatch := workspaceMismatchForCheckpoint(baseID, laneRoots, requested)
	mismatch.Err = mismatchErr
	return mismatch
}

func workspaceMismatchForReadErr(branchRoot string, requested []projectroot.RootRef, err error) *WorkspaceMismatchError {
	reqPath := FirstNonOutsideRoot(requested)
	return &WorkspaceMismatchError{
		LaneRoot:      projectroot.RootRef{Path: branchRoot},
		RequestedPath: reqPath,
		Err:           err,
	}
}

func workspaceMismatchForCheckpoint(resultID string, cpRoots, requested []projectroot.RootRef) *WorkspaceMismatchError {
	_, diffLane, diffReq := SameRootSet(cpRoots, requested)
	reqPath := FirstNonOutsideRoot(requested)
	if diffReq.Path != "" {
		reqPath = filepath.Clean(diffReq.Path)
	}
	return &WorkspaceMismatchError{
		LaneRoot:      diffLane,
		RequestedPath: reqPath,
		BaseResultID:  strings.TrimSpace(resultID),
	}
}

func workspaceMismatchForCheckpointErr(resultID string, requested []projectroot.RootRef, err error) *WorkspaceMismatchError {
	reqPath := FirstNonOutsideRoot(requested)
	return &WorkspaceMismatchError{
		RequestedPath: reqPath,
		BaseResultID:  strings.TrimSpace(resultID),
		Err:           err,
	}
}

// resolveFolderSource returns the workspace folders recorded for a job, falling
// back to the job's branch folder record on disk for older jobs without
// workspace_roots_json. Unknown or unreadable metadata returns an error.
func resolveFolderSource(src workerrecords.FolderSource) ([]projectroot.RootRef, error) {
	saved, err := jobstate.DecodeWorkspaceRoots(src.RootsJSON)
	if err != nil {
		return nil, fmt.Errorf("recorded workspace folders unreadable: %w", err)
	}
	if len(saved) > 0 {
		return jobstate.RootRefs(saved), nil
	}
	branchRoot := resolveBranchRootForSource(src)
	if branchRoot == "" {
		return nil, fmt.Errorf("workspace folders are unknown (no recorded folder list or branch folder)")
	}
	laneRoots, err := workspace.LoadBranchRoots(branchRoot)
	if err != nil {
		return nil, fmt.Errorf("workspace folders are unknown (branch record %q unreadable: %w)", branchRoot, err)
	}
	if len(laneRoots) == 0 {
		return nil, fmt.Errorf("workspace folders are unknown (branch record %q recorded no folders)", branchRoot)
	}
	return laneRoots, nil
}

// checkBaseFolders refuses a base result unless its folders are among the
// requested ones. Its changes are kept per folder, so one attached since then
// is prepared as it is. Unknown or unreadable folders are refused.
func checkBaseFolders(src workerrecords.FolderSource, resultID string, requested []projectroot.RootRef) error {
	base, err := resolveFolderSource(src)
	if err != nil {
		return workspaceMismatchForCheckpointErr(resultID, requested, err)
	}
	if matched, changed, _ := SameRootSet(base, requested); !matched && changed.ID != "" {
		return workspaceMismatchForCheckpoint(resultID, base, requested)
	}
	return nil
}

func resolveBranchRootForSource(src workerrecords.FolderSource) string {
	if rel := strings.TrimSpace(src.WorkspaceRel); rel != "" {
		if filepath.IsAbs(rel) {
			return filepath.Clean(rel)
		}
		if dataDir := strings.TrimSpace(src.DataDir); dataDir != "" {
			if phys, err := workerplacement.PhysicalFromLogical(dataDir, rel); err == nil && strings.TrimSpace(phys) != "" {
				return filepath.Clean(phys)
			}
		}
	}
	if prep := strings.TrimSpace(src.PreparationRef); prep != "" {
		return filepath.Clean(prep)
	}
	return ""
}

// CheckFolders identifies the first unavailable workspace folder.
func CheckFolders(roots []projectroot.RootRef) (projectroot.RootRef, error) {
	for _, root := range roots {
		if root.Outside || root.Path == "" {
			continue
		}
		root.Path = filepath.Clean(root.Path)
		info, err := os.Stat(root.Path)
		if err != nil {
			return root, err
		}
		if !info.IsDir() {
			return root, fmt.Errorf("%w: %q is not a directory", projectroot.ErrInvalidRootSet, root.Path)
		}
	}
	return projectroot.RootRef{}, nil
}

func primaryRootID(roots []projectroot.RootRef) string {
	for _, r := range roots {
		if r.IsPrimary && !r.Outside && r.ID != "" {
			return r.ID
		}
	}
	for _, r := range roots {
		if !r.Outside && r.ID != "" {
			return r.ID
		}
	}
	return ""
}
