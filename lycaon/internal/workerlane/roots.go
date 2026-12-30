package workerlane

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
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
	var mismatchErr error
	if facts.HasUnlandedBase() || facts.BaseState == BaseStateUnknown {
		baseID = facts.BaseResultID
	}
	if facts.BaseState == BaseStateUnknown && facts.BaseUnknownReason != "" {
		mismatchErr = fmt.Errorf("%w: %s", ErrStackedBaseUnavailable, facts.BaseUnknownReason)
	}
	return &WorkspaceMismatchError{
		LanePath:      lanePath,
		LaneLabel:     laneLabel,
		RequestedPath: reqPath,
		BaseResultID:  baseID,
		Err:           mismatchErr,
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

func workspaceMismatchForCheckpoint(resultID string, cpRoots, requested []projectroot.RootRef) *WorkspaceMismatchError {
	_, diffLane, diffReq := SameRootSet(cpRoots, requested)
	lanePath, laneLabel := FirstNonOutsideRoot(cpRoots)
	if strings.TrimSpace(diffLane.Path) != "" {
		lanePath = filepath.Clean(strings.TrimSpace(diffLane.Path))
		laneLabel = RootLabel(diffLane)
	}
	reqPath, _ := FirstNonOutsideRoot(requested)
	if strings.TrimSpace(diffReq.Path) != "" {
		reqPath = filepath.Clean(strings.TrimSpace(diffReq.Path))
	}
	return &WorkspaceMismatchError{
		LanePath:      lanePath,
		LaneLabel:     laneLabel,
		RequestedPath: reqPath,
		BaseResultID:  strings.TrimSpace(resultID),
	}
}

func workspaceMismatchForCheckpointErr(resultID string, requested []projectroot.RootRef, err error) *WorkspaceMismatchError {
	reqPath, _ := FirstNonOutsideRoot(requested)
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
	if raw := strings.TrimSpace(src.RootsJSON); raw != "" {
		var saved []api.WorkerJobRoot
		if err := json.Unmarshal([]byte(raw), &saved); err != nil {
			return nil, fmt.Errorf("recorded workspace folders unreadable: %w", err)
		}
		if len(saved) == 0 {
			return nil, fmt.Errorf("recorded workspace folders are empty")
		}
		out := make([]projectroot.RootRef, 0, len(saved))
		seen := make(map[string]struct{}, len(saved))
		primaries := 0
		for i, r := range saved {
			id := strings.TrimSpace(r.ID)
			p := strings.TrimSpace(r.Path)
			if id == "" || p == "" {
				return nil, fmt.Errorf("recorded workspace folder %d missing id or path", i)
			}
			if _, dup := seen[id]; dup {
				return nil, fmt.Errorf("recorded workspace folders have duplicate id %q", id)
			}
			seen[id] = struct{}{}
			if r.IsPrimary {
				primaries++
			}
			out = append(out, projectroot.RootRef{
				ID:        id,
				Label:     strings.TrimSpace(r.Label),
				Path:      filepath.Clean(p),
				IsPrimary: r.IsPrimary,
			})
		}
		if primaries != 1 {
			return nil, fmt.Errorf("recorded workspace folders must name one primary folder, got %d", primaries)
		}
		return out, nil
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

func verifyRootsExist(roots []projectroot.RootRef) error {
	for _, r := range roots {
		if r.Outside || strings.TrimSpace(r.Path) == "" {
			continue
		}
		if _, err := os.Stat(filepath.Clean(strings.TrimSpace(r.Path))); err != nil {
			return fmt.Errorf("folder %q is unavailable: %w", filepath.Clean(strings.TrimSpace(r.Path)), err)
		}
	}
	return nil
}

func primaryRootID(roots []projectroot.RootRef) string {
	for _, r := range roots {
		if r.IsPrimary && !r.Outside && strings.TrimSpace(r.ID) != "" {
			return strings.TrimSpace(r.ID)
		}
	}
	for _, r := range roots {
		if !r.Outside && strings.TrimSpace(r.ID) != "" {
			return strings.TrimSpace(r.ID)
		}
	}
	return ""
}
