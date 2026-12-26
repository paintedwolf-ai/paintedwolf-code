package overlayplan

import (
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// LatestResult groups a worker's open rounds, newest first.
type LatestResult struct {
	Worker, Handle string
	Jobs           []api.WorkerTask
}

// Build lists the recorded paths of every round that lands with a result.
func Build(pending []LatestResult) api.OverlayMergePlan {
	if len(pending) == 0 {
		return api.OverlayMergePlan{}
	}
	pathToHandles := map[string][]string{}
	entries := make([]api.OverlayMergePlanEntry, 0, len(pending))
	for _, named := range pending {
		var paths []string
		for _, job := range named.Jobs {
			paths = append(paths, planPaths(job)...)
		}
		paths = idset.UnionSorted(paths)
		for _, p := range paths {
			pathToHandles[p] = append(pathToHandles[p], named.Handle)
		}
		entries = append(entries, api.OverlayMergePlanEntry{OverlayID: named.Handle, Worker: named.Worker, AgentType: strings.TrimSpace(named.Jobs[0].AgentType), ChangedPaths: paths})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].OverlayID < entries[j].OverlayID })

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
