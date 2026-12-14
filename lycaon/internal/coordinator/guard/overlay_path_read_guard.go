package guard

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/pkg/api"
)

// CoordinatorOverlayPathReadForbiddenCode rejects coordinator access under worker sandboxes.
const CoordinatorOverlayPathReadForbiddenCode = "COORDINATOR_OVERLAY_PATH_READ_FORBIDDEN"

// ObserveCoordinatorWorkerBranchPath stamps path_is_worker_branch when a
// coordinator tool names a worker-branch path.
func ObserveCoordinatorWorkerBranchPath(
	sess *api.Session,
	toolName string,
	args map[string]any,
	gc *oar.GuardContext,
) {
	if gc == nil || sess == nil || sess.IsWorkerChild() {
		return
	}
	toolName = strings.TrimSpace(strings.ToLower(toolName))
	gc.Invocation.Tool = toolName
	gc.DeriveToolClassFacts()
	path := coordinatorWorkerBranchPath(args)
	gc.Workers.PathIsWorkerBranch = path != ""
	if gc.Workers.PathIsWorkerBranch {
		gc.PutRejectData(CoordinatorOverlayPathReadForbiddenCode, map[string]any{
			"tool": toolName,
			"path": enginepaths.WorkerBranchDisplayRel(path),
		})
	}
}

// coordinatorWorkerBranchPath returns the first worker-branch path named
// anywhere in the arguments. Every string value is checked, at any depth and
// in key order, so a tool cannot reach a worker branch through an argument
// that is not called path.
func coordinatorWorkerBranchPath(args map[string]any) string {
	return workerBranchPathIn(args)
}

func workerBranchPathIn(v any) string {
	switch val := v.(type) {
	case string:
		if p := normalizeCoordinatorPath(val); enginepaths.IsWorkerBranchPath(p) {
			return p
		}
	case []string:
		for _, item := range val {
			if p := workerBranchPathIn(item); p != "" {
				return p
			}
		}
	case []any:
		for _, item := range val {
			if p := workerBranchPathIn(item); p != "" {
				return p
			}
		}
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(val)) {
			if p := workerBranchPathIn(val[key]); p != "" {
				return p
			}
		}
	}
	return ""
}

func normalizeCoordinatorPath(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	return filepath.ToSlash(raw)
}
