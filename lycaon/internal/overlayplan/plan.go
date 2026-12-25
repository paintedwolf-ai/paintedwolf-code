package overlayplan

import (
	"cmp"
	"errors"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/idset"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// Judgement is how a result merges with the project and with the other open
// results, as they are when it is asked for.
type Judgement struct {
	Order api.WorkerPromoteOrderKind
	// After names the jobs the result merges cleanly only after, and Before
	// those it no longer merges cleanly after.
	After, Before []string
	// CleanPaths land as they merge. ConflictPaths do not merge, BrokenPaths merge
	// to text that does not parse, and UncheckedPaths may.
	CleanPaths, ConflictPaths, BrokenPaths, UncheckedPaths []string
	// Files says of each file shared with other results how it is ordered.
	Files []FileOrder
	// Needs is what a landing without further input wants first, or empty.
	Needs Reason
}

// Judged is a Judgement or, with Err, why there is none.
type Judged struct {
	Judgement
	Err error
}

// FileOrder is how one file of a result is ordered among the open results that
// change it too. Those it builds on or that build on it are only named.
type FileOrder struct {
	Path                    string
	ChangedBy               []string
	Order                   api.WorkerPromoteOrderKind
	PromoteAfter, BlockedBy []string
	Finding                 Finding
}

// Finding is what the order of one file rests on. The pack words it for the reader.
type Finding string

const (
	FindingLandsAfter    Finding = "lands_after"
	FindingUnknown       Finding = "unknown"
	FindingPartlySettled Finding = "partly_settled"
	FindingLandsFirst    Finding = "lands_first"
	FindingEitherOrder   Finding = "either_order"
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
	// Merges asks how results merge. Without it, only what they build on orders them.
	Merges bool
	// Judged says that by job, for every result the host would admit. When it is
	// nil, they are not judged yet.
	Judged map[string]Judged
	// Results maps each job with unlanded changes to its result.
	Results map[string]Result
	// Roots are the roots a job's paths are spelled against.
	Roots func(task api.WorkerTask) []projectroot.RootRef
	// Stored lists the files the host stored a job's result as changing, by root.
	// When it is nil or holds no list, the plan reads the paths the worker reported.
	Stored func(task api.WorkerTask) ([]Path, bool)
	// Lineage says what each result carries. When it is nil, each carries only
	// its own changes.
	Lineage *resultlineage.Lineage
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
	// These are the result's Judgement, and Merge is whether there is one. Unjudged is
	// why it could not be worked out.
	Order                                                  api.WorkerPromoteOrderKind
	CleanPaths, ConflictPaths, BrokenPaths, UncheckedPaths []string
	Merge                                                  api.WorkerMergeOutlook
	Unjudged                                               error
	// After must land before this result: the results it builds on, and those
	// it merges cleanly only after. Before no longer merge cleanly once it landed.
	After, Before []string
	// Promotable reports that the host admits a landing of the result and, once it
	// was judged, that it would land now without further input.
	Promotable bool
	// Needs is what it wants first when it is admitted and would not land.
	Needs Reason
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

// Build plans the landing of every unlanded result, named by handle. A round
// that a later one of its worker carries lands with it, so only the last of them
// takes a place, and a result built on an earlier one lands after the last.
func Build(sessionID string, tasks []api.WorkerTask, src Sources) Plan {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return Plan{}
	}
	var open []api.WorkerTask
	for _, task := range tasks {
		named := src.Results[task.ID]
		if strings.TrimSpace(task.ParentSessionID) != sessionID || !task.MergeStatus.IsInFlight() || named.Handle == "" {
			continue
		}
		open = append(open, task)
	}
	if len(open) == 0 {
		return Plan{}
	}
	slices.SortFunc(open, func(a, b api.WorkerTask) int { return cmp.Compare(a.ID, b.ID) })
	holds := map[string]carried{}
	// last is the latest round of the same worker that carries a job.
	last := map[string]Result{}
	for _, task := range open {
		named := src.Results[task.ID]
		holds[task.ID] = src.carried(task.ID)
		for _, id := range holds[task.ID].jobs {
			if at := src.Results[id]; at.WorkerID == named.WorkerID && named.Round > max(at.Round, last[id].Round) {
				last[id] = named
			}
		}
	}
	// carriers names the other workers' results that land what the jobs changed.
	carriers := func(jobIDs []string, of Result) []string {
		var out []string
		for _, id := range jobIDs {
			id = strings.TrimSpace(id)
			if at := src.Results[id]; at.WorkerID != of.WorkerID {
				out = appendMissing(out, []string{cmp.Or(last[id].Handle, at.Handle)}, of.Handle)
			}
		}
		return out
	}

	plan := Plan{Entries: make([]Entry, 0, len(open))}
	bases := map[string][]string{}
	// merges says of each entry whether how it merges can matter: a superseded
	// round lands with a later one.
	var merges []bool
	for _, task := range open {
		named := src.Results[task.ID]
		entry := Entry{
			JobID: task.ID, Handle: named.Handle, Worker: named.Worker, AgentType: strings.TrimSpace(task.AgentType),
			finished: task.Status == api.WorkerStatusComplete,
			current:  last[task.ID].Handle == "" && named.Refused != ReasonWorkerClosed,
		}
		entry.Paths, entry.whole = src.paths(task)
		line := holds[task.ID]
		bases[named.Handle] = carriers(line.jobs, named)
		entry.After = slices.Clone(bases[named.Handle])
		entry.Reason = refuse(task.MergeStatus, named.Refused, line.refusal)
		entry.Promotable = entry.Reason == ""
		merges = append(merges, entry.Promotable && entry.current && entry.finished)
		switch carrier := last[task.ID]; {
		case entry.Reason == ReasonBaseLanding:
			for _, id := range line.landings {
				entry.BlockedBy = appendMissing(entry.BlockedBy, []string{src.Results[id].Handle}, named.Handle)
			}
		case entry.Reason != "":
		case carrier.Handle != "":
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
	for i := range plan.Entries {
		e, named := &plan.Entries[i], src.Results[open[i].ID]
		if !src.Merges || !e.Promotable {
			continue
		}
		if src.Judged == nil {
			e.Merge = api.WorkerMergeOutlookPending
			continue
		}
		judged, known := src.Judged[e.JobID]
		if e.Unjudged = judged.Err; !known {
			e.Unjudged = errors.New("the result was not among those judged")
		}
		e.Merge = api.WorkerMergeOutlookJudged
		if e.Needs = judged.Needs; e.Unjudged != nil {
			e.Needs, e.Merge = cmp.Or(e.Needs, ReasonUnreadable), api.WorkerMergeOutlookUnknown
		}
		if e.Promotable = e.Needs == ""; e.Needs == NeedsOthersFirst {
			e.BlockedBy = carriers(judged.After, named)
		}
		e.CleanPaths, e.ConflictPaths = judged.CleanPaths, judged.ConflictPaths
		e.BrokenPaths, e.UncheckedPaths = judged.BrokenPaths, judged.UncheckedPaths
		if !merges[i] {
			continue
		}
		before := carriers(judged.Before, named)
		e.Order = judged.Order
		e.After = appendMissing(e.After, carriers(judged.After, named), e.Handle)
		// A result never lands before what it builds on, whatever judging one round found.
		e.Before = slices.DeleteFunc(before, func(id string) bool { return slices.Contains(bases[e.Handle], id) })
	}
	withholdOnBases(plan.Entries, bases)
	plan.Sequence = place(plan.Entries, bases, plan.Shared)
	if src.Merges && src.Judged == nil {
		// How they merge may order them otherwise.
		plan.Sequence = nil
	}
	return plan
}

// Admitted names the jobs whose results the host would land.
func (p Plan) Admitted() (jobIDs []string) {
	for _, e := range p.Entries {
		if e.Promotable {
			jobIDs = append(jobIDs, e.JobID)
		}
	}
	return jobIDs
}

// Waits is why a result cannot land now or, when it can, why it has no place.
func (e Entry) Waits() Reason { return cmp.Or(e.Needs, e.Reason) }

// Outlook says whether the host would refuse to land the result as it stands and,
// when somebody has to choose, which of its files conflict. known is false until
// how it merges was judged.
func (e Entry) Outlook() (refused bool, conflicts []Path, known bool) {
	if e.Promotable {
		return false, nil, e.Merge == api.WorkerMergeOutlookJudged
	}
	if e.Needs == ReasonTooManyFiles {
		return false, nil, false
	}
	if e.Needs == NeedsResolution {
		conflicts = slices.DeleteFunc(slices.Clone(e.Paths), func(path Path) bool {
			return !slices.Contains(e.ConflictPaths, path.Display)
		})
	}
	return true, conflicts, true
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
			CleanPaths: e.CleanPaths, ConflictPaths: e.ConflictPaths, BrokenPaths: e.BrokenPaths, PromoteOrder: e.Order,
			PromoteAfter: e.After, BlockedBy: e.Before, Merge: e.Merge, Needs: string(e.Needs),
		})
	}
	return out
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
