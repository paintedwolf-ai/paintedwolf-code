package overlayplan

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// LatestResult names a job whose result is its worker's latest.
type LatestResult struct {
	Worker, Handle string
}

// Build assembles a session-level overlap graph over each
// worker's latest pending result, named by handle. Landing that result
// disposes the worker's earlier rounds, so they take no place of their own.
func Build(
	sessionID string,
	tasks []api.WorkerTask,
	latest map[string]LatestResult,
) api.OverlayMergePlan {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return api.OverlayMergePlan{}
	}
	var pending []api.WorkerTask
	for _, task := range tasks {
		if strings.TrimSpace(task.ParentSessionID) != sessionID {
			continue
		}
		if task.Status != api.WorkerStatusComplete || !task.MergeStatus.IsInFlight() {
			continue
		}
		if latest[task.ID].Handle == "" {
			continue
		}
		pending = append(pending, task)
	}
	if len(pending) == 0 {
		return api.OverlayMergePlan{}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })

	pathToHandles := map[string][]string{}
	entries := make([]api.OverlayMergePlanEntry, 0, len(pending))

	for _, task := range pending {
		named := latest[task.ID]
		paths := planPaths(task)
		for _, p := range paths {
			pathToHandles[p] = append(pathToHandles[p], named.Handle)
		}
		entry := api.OverlayMergePlanEntry{
			OverlayID:    named.Handle,
			Worker:       named.Worker,
			AgentType:    strings.TrimSpace(task.AgentType),
			ChangedPaths: paths,
		}
		entries = append(entries, entry)
	}

	for path := range pathToHandles {
		pathToHandles[path] = idset.UnionSorted(nil, pathToHandles[path])
	}

	var shared []api.OverlayMergeSharedPath
	for path, ids := range pathToHandles {
		if len(ids) < 2 {
			continue
		}
		shared = append(shared, api.OverlayMergeSharedPath{
			Path:       path,
			OverlayIDs: ids,
		})
	}
	sort.Slice(shared, func(i, j int) bool { return shared[i].Path < shared[j].Path })

	return api.OverlayMergePlan{
		PendingCount: len(pending),
		SharedPaths:  shared,
		Entries:      entries,
	}
}

func planPaths(task api.WorkerTask) []string {
	if task.Result == nil || task.Result.ChangeReport == nil {
		return nil
	}
	paths := task.Result.ChangeReport.ChangedPaths
	seen := map[string]struct{}{}
	var out []string
	for _, p := range paths {
		if p == "" || p == "." || sandbox.HasParentTraversal(p) {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
