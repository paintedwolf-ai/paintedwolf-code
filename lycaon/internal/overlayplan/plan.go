package overlayplan

import (
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// LatestResult groups a worker's open rounds, newest first. Handle is empty when
// the worker's rounds could not be read.
type LatestResult struct {
	Worker, Handle string
	Jobs           []api.WorkerTask
}

// Plan keeps job identity private. A summary belongs to one round and
// cannot describe a result carrying several rounds.
type Plan struct {
	api.OverlayMergePlan
	SingleRoundJob map[string]string `json:"-"`
}

// Build lists the recorded paths of every round that lands with a result, and
// names the workers whose results could not be read.
func Build(pending []LatestResult) Plan {
	if len(pending) == 0 {
		return Plan{}
	}
	pathToHandles := map[string][]string{}
	entries := make([]api.OverlayMergePlanEntry, 0, len(pending))
	jobs := make(map[string]string)
	var unreadable []string
	for _, named := range pending {
		if named.Handle == "" {
			unreadable = append(unreadable, named.Worker)
			continue
		}
		if len(named.Jobs) == 1 {
			jobs[named.Handle] = named.Jobs[0].ID
		}
		var paths []string
		for _, job := range named.Jobs {
			paths = append(paths, planPaths(job)...)
		}
		slices.Sort(paths)
		paths = slices.Compact(paths)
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

	return Plan{SingleRoundJob: jobs, OverlayMergePlan: api.OverlayMergePlan{
		PendingCount:      len(entries),
		SharedPaths:       shared,
		Entries:           entries,
		UnreadableWorkers: unreadable,
	}}
}

func planPaths(task api.WorkerTask) []string {
	if task.Result == nil || task.Result.ChangeReport == nil {
		return nil
	}
	paths := task.Result.ChangeReport.ChangedPaths
	var out []string
	for _, p := range paths {
		if p == "" || p == "." || sandbox.HasParentTraversal(p) {
			continue
		}
		out = append(out, p)
	}
	return out
}
