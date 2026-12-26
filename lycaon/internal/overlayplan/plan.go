package overlayplan

import (
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// PreviewSnapshot is overlay-level fields from the latest preview_overlay / promote_overlay.
type PreviewSnapshot struct {
	OverlapJobIDs  []string
	UnknownOverlap *api.WorkerUnknownOverlap
	PromoteOrder   api.WorkerPromoteOrderKind
	PromoteAfter   []string
	BlockedBy      []string
	CleanPaths     []string
	ConflictPaths  []string
}

// LatestResult names a job whose result is its worker's latest.
type LatestResult struct {
	Worker, Handle string
}

// Build assembles a session-level promote sequence and overlap graph over each
// worker's latest pending result, named by handle. Landing that result
// disposes the worker's earlier rounds, so they take no place of their own.
func Build(
	sessionID string,
	tasks []api.WorkerTask,
	preview func(sessionID, jobID string) (PreviewSnapshot, bool),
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
		// A future merge phase holds review open, but cannot authorize
		// previewing an overlay or recommending it for promotion.
		if task.Status != api.WorkerStatusComplete || !task.MergeStatus.IsInFlight() {
			continue
		}
		if latest[task.ID].Handle == "" {
			continue
		}
		pending = append(pending, task)
	}
	handles := func(jobIDs []string) []string {
		var out []string
		for _, id := range jobIDs {
			if h := latest[strings.TrimSpace(id)].Handle; h != "" {
				out = append(out, h)
			}
		}
		return out
	}
	if len(pending) == 0 {
		return api.OverlayMergePlan{}
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ID < pending[j].ID })

	overlaps := map[string][]string{}
	pathToHandles := map[string][]string{}
	entries := make([]api.OverlayMergePlanEntry, 0, len(pending))
	promotableEntries := make([]api.OverlayMergePlanEntry, 0, len(pending))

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
		if snap, ok := preview(sessionID, task.ID); ok {
			entry.PromoteOrder = snap.PromoteOrder
			overlaps[named.Handle] = handles(snap.OverlapJobIDs)
			entry.UnknownOverlap = snap.UnknownOverlap.Clone()
			entry.PromoteAfter = handles(snap.PromoteAfter)
			entry.BlockedBy = handles(snap.BlockedBy)
			entry.ConflictPaths = append([]string(nil), snap.ConflictPaths...)
			entry.CleanPaths = append([]string(nil), snap.CleanPaths...)
		} else {
			entry.PreviewStale = true
		}
		entries = append(entries, entry)
		if promotableOverlayLeg(task) {

			promotableEntries = append(promotableEntries, entry)
		}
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

	sequence := promoteSequence(promotableEntries, overlaps)

	return api.OverlayMergePlan{
		PendingCount:    len(pending),
		PromoteSequence: sequence,
		SharedPaths:     shared,
		Entries:         entries,
	}
}

// Legacy results without an envelope or report retain their prior behavior.
// When present, each signal must positively allow recommending promotion.
func promotableOverlayLeg(task api.WorkerTask) bool {
	if task.Result == nil {
		return true
	}
	if report := task.Result.CompletionReport; report != nil && report.LegStatus != api.CompletionLegStatusComplete {
		return false
	}
	if task.Result.Status == "" {
		return true
	}
	status, declared := task.Result.DeclaredStatus()
	return declared && status.IsSucceeded()
}

func planPaths(task api.WorkerTask) []string {
	if task.Result != nil && task.Result.ChangeReport != nil {
		if paths := normalizePlanPaths(task.Result.ChangeReport.ChangedPaths); len(paths) > 0 {
			return paths
		}
	}
	if len(task.TouchedPaths) > 0 {
		return normalizePlanPaths(task.TouchedPaths)
	}
	return nil
}

func normalizePlanPaths(paths []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, raw := range paths {
		p := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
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

// Shared results form groups. Withhold a group with an unproven pair or a
// cycle, while keeping unrelated results available for landing.
func promoteSequence(entries []api.OverlayMergePlanEntry, overlaps map[string][]string) []string {
	links := map[string][]string{}
	blocked := map[string]bool{}
	before := map[string][]string{}
	degree := map[string]int{}
	independent := func(a, b api.OverlayMergePlanEntry) bool {
		return a.PromoteOrder == api.WorkerPromoteOrderIndependent && slices.Contains(overlaps[a.OverlayID], b.OverlayID)
	}
	precedes := func(a, b api.OverlayMergePlanEntry) bool {
		return slices.Contains(a.BlockedBy, b.OverlayID) || slices.Contains(b.PromoteAfter, a.OverlayID)
	}
	for i, a := range entries {
		id := a.OverlayID
		if a.PromoteOrder == api.WorkerPromoteOrderUnknown || a.UnknownOverlap != nil {
			return nil
		}
		if a.PromoteOrder == api.WorkerPromoteOrderSequential {
			blocked[id] = true
		}
		degree[id] = 0
		for _, b := range entries[:i] {
			other := b.OverlayID
			ab, ba := precedes(a, b), precedes(b, a)
			if !ab && !ba && !entriesSharePath(a, b) && !slices.Contains(overlaps[id], other) && !slices.Contains(overlaps[other], id) {
				continue
			}
			links[id] = append(links[id], other)
			links[other] = append(links[other], id)
			switch {
			case ab && ba:
				blocked[id] = true
			case ab:
				before[id] = append(before[id], other)
				degree[other]++
			case ba:
				before[other] = append(before[other], id)
				degree[id]++
			case !independent(a, b) && !independent(b, a):
				blocked[id] = true
			}
		}
	}
	var ready, sequence []string
	for id, count := range degree {
		if count == 0 {
			ready = append(ready, id)
		}
	}
	for len(ready) != 0 {
		sort.Strings(ready)
		first := ready[0]
		ready = ready[1:]
		sequence = append(sequence, first)
		for _, id := range before[first] {
			degree[id]--
			if degree[id] == 0 {
				ready = append(ready, id)
			}
		}
	}
	var unresolved []string
	for id, count := range degree {
		if count > 0 || blocked[id] {
			blocked[id] = true
			unresolved = append(unresolved, id)
		}
	}
	for len(unresolved) > 0 {
		for _, id := range links[unresolved[0]] {
			if !blocked[id] {
				blocked[id] = true
				unresolved = append(unresolved, id)
			}
		}
		unresolved = unresolved[1:]
	}
	return slices.DeleteFunc(sequence, func(id string) bool { return blocked[id] })
}

func entriesSharePath(a, b api.OverlayMergePlanEntry) bool {
	if len(a.ChangedPaths) == 0 || len(b.ChangedPaths) == 0 {
		return false
	}
	set := map[string]struct{}{}
	for _, p := range a.ChangedPaths {
		set[p] = struct{}{}
	}
	for _, p := range b.ChangedPaths {
		if _, ok := set[p]; ok {
			return true
		}
	}
	return false
}
