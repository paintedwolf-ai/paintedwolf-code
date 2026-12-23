package overlayplan

import (
	"cmp"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// PreviewSnapshot is overlay-level fields from the latest preview_overlay / promote_overlay.
type PreviewSnapshot struct {
	PromoteOrder  api.WorkerPromoteOrderKind
	PromoteAfter  []string
	BlockedBy     []string
	CleanPaths    []string
	ConflictPaths []string
}

// LatestResult names a job whose result is its worker's latest.
type LatestResult struct {
	Worker, Handle string
}

// Sources are the host facts a plan reads.
type Sources struct {
	// Preview is the job's latest preview, if one ran.
	Preview func(jobID string) (PreviewSnapshot, bool)
	// Latest maps the job of each worker's latest result to its names.
	Latest map[string]LatestResult
	// Roots are the roots a job's paths are spelled against.
	Roots func(task api.WorkerTask) []projectroot.RootRef
	// Lookup loads a job a stacked result builds on. Nil looks among the planned tasks.
	Lookup func(jobID string) (api.WorkerTask, bool)
	// Accepts reports whether the promoter can read a stacked result. Nil accepts all.
	Accepts func(task api.WorkerTask) bool
}

// Path is one changed path. RootID and Rel identify it; Display is how the
// result spells it.
type Path struct {
	RootID, Rel, Display string
}

type pathKey struct{ root, rel string }

func (p Path) key() pathKey { return pathKey{p.RootID, p.Rel} }

func comparePaths(a, b Path) int {
	return cmp.Or(cmp.Compare(a.RootID, b.RootID), cmp.Compare(a.Rel, b.Rel))
}

// SharedPath is a path two or more pending results change.
type SharedPath struct {
	Path
	Handles []string
}

// Entry is one worker's latest pending result in the plan.
type Entry struct {
	JobID, Handle, Worker, AgentType string
	Paths                            []Path
	PreviewKnown                     bool
	Order                            api.WorkerPromoteOrderKind
	After, BlockedBy                 []string
	CleanPaths, ConflictPaths        []string
	// Position is the result's place in the landing order from 1, or 0 when it has none.
	Position int
	// Refusal is why the result's ancestry cannot be planned.
	Refusal Refusal

	unfinished bool
}

// Promotable reports a result the plan gives a place.
func (e Entry) Promotable() bool { return e.Position > 0 }

// Plan orders the landing of each worker's latest pending result.
type Plan struct {
	Entries  []Entry
	Shared   []SharedPath
	Sequence []string
}

// Build plans the landing of each worker's latest pending result, named by
// handle. Landing that result disposes the worker's earlier rounds, so they
// take no place of their own.
func Build(sessionID string, tasks []api.WorkerTask, src Sources) Plan {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return Plan{}
	}
	var pending []api.WorkerTask
	for _, task := range tasks {
		if strings.TrimSpace(task.ParentSessionID) == sessionID && api.WorkerTaskOverlayOpen(&task) && src.Latest[task.ID].Handle != "" {
			pending = append(pending, task)
		}
	}
	if len(pending) == 0 {
		return Plan{}
	}
	slices.SortFunc(pending, func(a, b api.WorkerTask) int { return cmp.Compare(a.ID, b.ID) })
	if src.Lookup == nil {
		src.Lookup = lookupAmong(tasks)
	}
	handles := func(jobIDs []string) []string {
		var out []string
		for _, id := range jobIDs {
			if h := src.Latest[strings.TrimSpace(id)].Handle; h != "" {
				out = append(out, h)
			}
		}
		return out
	}

	plan := Plan{Entries: make([]Entry, 0, len(pending))}
	parents := map[string][]string{}
	for _, task := range pending {
		named := src.Latest[task.ID]
		entry := Entry{
			JobID: task.ID, Handle: named.Handle, Worker: named.Worker, AgentType: strings.TrimSpace(task.AgentType),
			Paths: planPaths(task, src.Roots), unfinished: unfinishedOverlayLeg(task),
		}
		if src.Preview != nil {
			if snap, ok := src.Preview(task.ID); ok {
				entry.PreviewKnown = true
				entry.Order = snap.PromoteOrder
				entry.After = handles(snap.PromoteAfter)
				entry.BlockedBy = handles(snap.BlockedBy)
				entry.ConflictPaths = slices.Clone(snap.ConflictPaths)
				entry.CleanPaths = slices.Clone(snap.CleanPaths)
			}
		}
		line := expand(task, src.Lookup, src.Accepts)
		entry.Refusal = line.refusal
		entry.BlockedBy = appendMissing(entry.BlockedBy, handles(line.cycle), named.Handle)
		parents[named.Handle] = handles(line.unlanded)
		plan.Entries = append(plan.Entries, entry)
	}
	plan.Shared = sharedPaths(plan.Entries)
	plan.Sequence = place(plan.Entries, parents, plan.Shared)
	return plan
}

// Wire is the plan as clients and the board read it.
func (p Plan) Wire() api.OverlayMergePlan {
	out := api.OverlayMergePlan{PendingCount: len(p.Entries), PromoteSequence: p.Sequence}
	for _, s := range p.Shared {
		out.SharedPaths = append(out.SharedPaths, api.OverlayMergeSharedPath{Path: s.Display, OverlayIDs: s.Handles})
	}
	for _, e := range p.Entries {
		var changed []string
		for _, at := range e.Paths {
			changed = append(changed, at.Display)
		}
		slices.Sort(changed)
		out.Entries = append(out.Entries, api.OverlayMergePlanEntry{
			OverlayID: e.Handle, Worker: e.Worker, AgentType: e.AgentType, ChangedPaths: changed,
			CleanPaths: e.CleanPaths, ConflictPaths: e.ConflictPaths, PromoteOrder: e.Order,
			PromoteAfter: e.After, BlockedBy: e.BlockedBy, PreviewStale: !e.PreviewKnown,
		})
	}
	return out
}

func lookupAmong(tasks []api.WorkerTask) func(string) (api.WorkerTask, bool) {
	byID := make(map[string]api.WorkerTask, len(tasks))
	for _, task := range tasks {
		byID[task.ID] = task
	}
	return func(id string) (api.WorkerTask, bool) {
		task, ok := byID[id]
		return task, ok
	}
}

func appendMissing(into, add []string, self string) []string {
	for _, id := range add {
		if id != self && !slices.Contains(into, id) {
			into = append(into, id)
		}
	}
	return into
}

func unfinishedOverlayLeg(task api.WorkerTask) bool {
	switch api.WorkerTaskLegStatus(task) {
	case "partial", "blocked":
		return true
	}
	if task.Result != nil {
		switch strings.TrimSpace(task.Result.Status) {
		case "partial", "blocked", "needs_decision":
			return true
		}
	}
	return false
}

func planPaths(task api.WorkerTask, rootsOf func(api.WorkerTask) []projectroot.RootRef) []Path {
	raw := task.TouchedPaths
	if task.Result != nil && task.Result.ChangeReport != nil && len(task.Result.ChangeReport.ChangedPaths) > 0 {
		raw = task.Result.ChangeReport.ChangedPaths
	}
	if len(raw) == 0 {
		return nil
	}
	var roots []projectroot.RootRef
	if rootsOf != nil {
		roots = rootsOf(task)
	}
	return ResolvePaths(roots, raw)
}

// ResolvePaths identifies display paths by root. A path no root resolves keeps
// its spelling under no root, so it is never taken for another root's file.
func ResolvePaths(roots []projectroot.RootRef, displays []string) []Path {
	seen := map[pathKey]bool{}
	var out []Path
	for _, raw := range displays {
		display := filepath.ToSlash(filepath.Clean(strings.TrimSpace(raw)))
		if display == "." || sandbox.HasParentTraversal(display) {
			continue
		}
		p := Path{Rel: display, Display: display}
		if root, rel, ok := projectroot.ParseBaselinePath(roots, display); ok {
			p.RootID, p.Rel = root.ID, rel
		}
		if !seen[p.key()] {
			seen[p.key()] = true
			out = append(out, p)
		}
	}
	slices.SortFunc(out, comparePaths)
	return out
}

// sharedPaths finds the files two or more results change. A result's paths
// include the folders it created; results that only add to one folder share no file.
func sharedPaths(entries []Entry) []SharedPath {
	index := map[pathKey]*SharedPath{}
	fileIn := map[pathKey]bool{}
	for _, e := range entries {
		folders := foldersOf(e.Paths)
		for _, p := range e.Paths {
			row := index[p.key()]
			if row == nil {
				row = &SharedPath{Path: p}
				index[p.key()] = row
			}
			row.Handles = append(row.Handles, e.Handle)
			if !folders[p.key()] {
				fileIn[p.key()] = true
			}
		}
	}
	var out []SharedPath
	for key, row := range index {
		if row.Handles = idset.UnionSorted(nil, row.Handles); len(row.Handles) > 1 && fileIn[key] {
			out = append(out, *row)
		}
	}
	slices.SortFunc(out, func(a, b SharedPath) int { return comparePaths(a.Path, b.Path) })
	return out
}

// foldersOf is every folder that holds one of paths.
func foldersOf(paths []Path) map[pathKey]bool {
	folders := map[pathKey]bool{}
	for _, p := range paths {
		for dir := path.Dir(p.Rel); dir != "." && dir != "/" && !folders[pathKey{p.RootID, dir}]; dir = path.Dir(dir) {
			folders[pathKey{p.RootID, dir}] = true
		}
	}
	return folders
}
