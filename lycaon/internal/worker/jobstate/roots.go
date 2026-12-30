package jobstate

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

// DecodeWorkspaceRoots distinguishes a job with no recorded folders from an
// unreadable record. Only the former may use a retained branch as its source.
func DecodeWorkspaceRoots(raw string) ([]api.WorkerJobRoot, error) {
	if raw == "" {
		return nil, nil
	}
	var saved []api.WorkerJobRoot
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		return nil, err
	}
	if len(saved) == 0 {
		return nil, errors.New("recorded workspace folders are empty")
	}
	if err := ValidateWorkspaceRoots(saved); err != nil {
		return nil, err
	}
	return saved, nil
}

// ValidateWorkspaceRoots checks a recorded folder list as a whole:
// an empty list (older jobs) is valid; any non-empty list must give every
// entry a non-empty id and path, unique ids, and exactly one primary folder.
func ValidateWorkspaceRoots(roots []api.WorkerJobRoot) error {
	if len(roots) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(roots))
	primaries := 0
	for i, r := range roots {
		id := strings.TrimSpace(r.ID)
		path := strings.TrimSpace(r.Path)
		if id == "" || path == "" {
			return fmt.Errorf("workspace root %d missing id or path", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate workspace root id %q", id)
		}
		seen[id] = struct{}{}
		if r.IsPrimary {
			primaries++
		}
	}
	if primaries != 1 {
		return fmt.Errorf("workspace roots must name exactly one primary folder, got %d", primaries)
	}
	return nil
}

// RootRefs preserves folder roles and variables when restoring a recorded job.
func RootRefs(roots []api.WorkerJobRoot) []projectroot.RootRef {
	var refs []projectroot.RootRef
	for _, root := range roots {
		ref := projectroot.RootRef(root)
		ref.ID = strings.TrimSpace(ref.ID)
		ref.Path = strings.TrimSpace(ref.Path)
		refs = append(refs, ref)
	}
	return refs
}
