package overlayplan

import (
	"cmp"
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
	ID string
	// Current reports that every project file the preview read is unchanged.
	Current       bool
	PromoteOrder  api.WorkerPromoteOrderKind
	PromoteAfter  []string
	BlockedBy     []string
	CleanPaths    []string
	ConflictPaths []string
}

// PreviewState is whether a result's latest preview still holds.
type PreviewState string

const (
	PreviewCurrent       PreviewState = "current"
	PreviewStale         PreviewState = "stale"
	PreviewNeverComputed PreviewState = "never_computed"
)

// Result is what a worker's records say about one job's result.
type Result struct {
	WorkerID, Worker, Handle string
	// Round orders the results of one worker.
	Round int64
	// Refused is why the worker's state admits no promotion, or empty.
	Refused Reason
	// Shelved reports changes left unlanded on purpose.
	Shelved bool
}

// Sources are the host facts a plan reads.
type Sources struct {
	// Preview is the job's latest preview, if one ran.
	Preview func(jobID string) (PreviewSnapshot, bool)
	// Results maps each job with unlanded changes to its result.
	Results map[string]Result
	// Roots are the roots a job's paths are spelled against.
	Roots func(task api.WorkerTask) []projectroot.RootRef
	// Stored lists the files the host stored a job's result as changing, by root.
	// When it is nil or holds no list, the plan reads the paths the worker reported.
	Stored func(task api.WorkerTask) ([]Path, bool)
	// Lookup loads a job a stacked result builds on. Nil looks among the planned tasks.
	Lookup func(jobID string) (api.WorkerTask, bool)
	// Accepts reports whether the promoter can read a stored result. Nil accepts all.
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

// Entry is one result whose changes have not landed.
type Entry struct {
	JobID, Handle, Worker, AgentType string
	Paths                            []Path
	// Preview says whether the result's latest preview still holds, and
	// PreviewID names it. Only a current one orders results and sorts paths.
	Preview                   PreviewState
	PreviewID                 string
	Order                     api.WorkerPromoteOrderKind
	CleanPaths, ConflictPaths []string
	// After must land before this result: the results it builds on, and those
	// its preview puts first. Before are those its preview puts after it.
	After, Before []string
	// Promotable reports that the host would land the result now.
	Promotable bool
	// Position is the result's place in the landing order from 1, or 0 when it has none.
	Position int
	// Reason is why the result has no place, and BlockedBy the results that hold it back.
	Reason    Reason
	BlockedBy []string

	// current is a result no later one carries, from a worker that takes more
	// work, and finished one whose round completed.
	current, finished bool
	// whole reports that the host stored the full list of Paths, each with its root.
	whole bool
}

// Plan orders the landing of the results whose changes have not landed.
type Plan struct {
	Entries  []Entry
	Shared   []SharedPath
	Sequence []string
	// Partial are the results whose list of files may lack some or name some
	// under no root, so Shared and Sequence may miss an overlap.
	Partial []string
}

// Build plans the landing of every unlanded result, named by handle. Landing a
// worker's latest result disposes its earlier rounds, so only the latest takes
// a place, and a result built on an earlier one lands after the latest.
func Build(sessionID string, tasks []api.WorkerTask, src Sources) Plan {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return Plan{}
	}
	var open []api.WorkerTask
	latest := map[string]Result{}
	for _, task := range tasks {
		named := src.Results[task.ID]
		if strings.TrimSpace(task.ParentSessionID) != sessionID || !unlanded(task.MergeStatus) || named.Handle == "" {
			continue
		}
		open = append(open, task)
		if at, ok := latest[named.WorkerID]; !ok || named.Round > at.Round {
			latest[named.WorkerID] = named
		}
	}
	if len(open) == 0 {
		return Plan{}
	}
	slices.SortFunc(open, func(a, b api.WorkerTask) int { return cmp.Compare(a.ID, b.ID) })
	if src.Lookup == nil {
		src.Lookup = lookupAmong(tasks)
	}
	// carriers names the results that land what the jobs changed.
	carriers := func(jobIDs []string, self string) []string {
		var out []string
		for _, id := range jobIDs {
			if named, ok := src.Results[strings.TrimSpace(id)]; ok {
				out = appendMissing(out, []string{latest[named.WorkerID].Handle}, self)
			}
		}
		return out
	}

	plan := Plan{Entries: make([]Entry, 0, len(open))}
	bases := map[string][]string{}
	for _, task := range open {
		named := src.Results[task.ID]
		entry := Entry{
			JobID: task.ID, Handle: named.Handle, Worker: named.Worker, AgentType: strings.TrimSpace(task.AgentType),
			finished: task.Status == api.WorkerStatusComplete,
			current:  latest[named.WorkerID].Handle == named.Handle && named.Refused != ReasonWorkerClosed,
		}
		entry.Paths, entry.whole = src.paths(task)
		line := expand(task, src.Lookup, src.Accepts)
		bases[named.Handle] = carriers(line.unlanded, named.Handle)
		entry.After = slices.Clone(bases[named.Handle])
		if snap := src.preview(&entry); snap.Current {
			entry.Order = snap.PromoteOrder
			entry.After = appendMissing(entry.After, carriers(snap.PromoteAfter, named.Handle), named.Handle)
			// A result never lands before what it builds on, whatever a preview of one round found.
			entry.Before = slices.DeleteFunc(carriers(snap.BlockedBy, named.Handle), func(id string) bool {
				return slices.Contains(bases[named.Handle], id)
			})
			entry.ConflictPaths, entry.CleanPaths = slices.Clone(snap.ConflictPaths), slices.Clone(snap.CleanPaths)
		}
		entry.Reason = Refuse(task.MergeStatus, named.Refused, line.refusal)
		entry.Promotable = entry.Reason == ""
		switch carrier := latest[named.WorkerID]; {
		case entry.Reason == ReasonCycle:
			for _, id := range line.cycle {
				entry.BlockedBy = appendMissing(entry.BlockedBy, []string{src.Results[id].Handle}, named.Handle)
			}
		case entry.Reason != "":
		case carrier.Handle != named.Handle:
			entry.Reason, entry.BlockedBy = ReasonSuperseded, []string{carrier.Handle}
		case named.Shelved:
			entry.Reason = ReasonShelved
		case !entry.finished || !promotableOverlayLeg(task):
			entry.Reason = ReasonUnfinished
		}
		plan.Entries = append(plan.Entries, entry)
	}
	plan.Shared = sharedPaths(plan.listed(func(e Entry) bool { return e.current }))
	for _, e := range plan.listed(func(e Entry) bool { return e.current && !e.whole }) {
		plan.Partial = append(plan.Partial, e.Handle)
	}
	withholdOnBases(plan.Entries, bases)
	plan.Sequence = place(plan.Entries, bases, plan.Shared)
	return plan
}

func (p Plan) listed(keep func(Entry) bool) []Entry {
	return slices.DeleteFunc(slices.Clone(p.Entries), func(e Entry) bool { return !keep(e) })
}

// Wire is the plan as clients and the board read it: the current results of finished rounds.
func (p Plan) Wire() api.OverlayMergePlan {
	listed := p.listed(func(e Entry) bool { return e.current && e.finished })
	out := api.OverlayMergePlan{PendingCount: len(listed), PromoteSequence: p.Sequence}
	for _, s := range sharedPaths(listed) {
		out.SharedPaths = append(out.SharedPaths, api.OverlayMergeSharedPath{Path: s.Display, OverlayIDs: s.Handles})
	}
	for _, e := range listed {
		var changed []string
		for _, path := range e.Paths {
			changed = append(changed, path.Display)
		}
		slices.Sort(changed)
		out.Entries = append(out.Entries, api.OverlayMergePlanEntry{
			OverlayID: e.Handle, Worker: e.Worker, AgentType: e.AgentType, ChangedPaths: changed,
			CleanPaths: e.CleanPaths, ConflictPaths: e.ConflictPaths, PromoteOrder: e.Order,
			PromoteAfter: e.After, BlockedBy: e.Before, PreviewStale: e.Preview != PreviewCurrent,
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
		if id != "" && id != self && !slices.Contains(into, id) {
			into = append(into, id)
		}
	}
	return into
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

// preview reads the entry's latest preview and records its state.
func (src Sources) preview(e *Entry) PreviewSnapshot {
	e.Preview = PreviewNeverComputed
	if src.Preview == nil {
		return PreviewSnapshot{}
	}
	snap, ok := src.Preview(e.JobID)
	switch {
	case !ok:
		return PreviewSnapshot{}
	case snap.Current:
		e.Preview = PreviewCurrent
	default:
		e.Preview = PreviewStale
	}
	e.PreviewID = snap.ID
	return snap
}

// paths lists what a result changes. whole reports that the host stored the
// list and every path in it has a root.
func (src Sources) paths(task api.WorkerTask) (paths []Path, whole bool) {
	var roots []projectroot.RootRef
	if src.Roots != nil {
		roots = src.Roots(task)
	}
	if src.Stored != nil {
		if stored, ok := src.Stored(task); ok {
			stored = slices.Clone(stored)
			for i, p := range stored {
				stored[i].Display = projectroot.BaselineDisplayPath(roots, p.RootID, p.Rel)
			}
			slices.SortFunc(stored, comparePaths)
			return stored, !slices.ContainsFunc(stored, func(p Path) bool { return p.RootID == "" })
		}
	}
	raw := task.TouchedPaths
	if task.Result != nil && task.Result.ChangeReport != nil && len(task.Result.ChangeReport.ChangedPaths) > 0 {
		raw = task.Result.ChangeReport.ChangedPaths
	}
	if len(raw) == 0 {
		return nil, false
	}
	return ResolvePaths(roots, raw), false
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

func sharedPaths(entries []Entry) []SharedPath {
	index := map[pathKey]*SharedPath{}
	for _, e := range entries {
		for _, p := range e.Paths {
			row := index[p.key()]
			if row == nil {
				row = &SharedPath{Path: p}
				index[p.key()] = row
			}
			row.Handles = append(row.Handles, e.Handle)
		}
	}
	var out []SharedPath
	for _, row := range index {
		if row.Handles = idset.UnionSorted(nil, row.Handles); len(row.Handles) > 1 {
			out = append(out, *row)
		}
	}
	slices.SortFunc(out, func(a, b SharedPath) int { return comparePaths(a.Path, b.Path) })
	return out
}
