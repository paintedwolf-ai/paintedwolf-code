package resultrelations

import (
	"cmp"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// Values of status in overlay_conflicts and result_preview.
const (
	StatusConflict = "conflict"
	StatusClean    = "clean"
	StatusUnknown  = "unknown"
	// StatusInvalidSyntax is a file that merges to text that does not parse.
	StatusInvalidSyntax = "invalid_syntax"
)

func (r reader) overlayPaths(ctx context.Context, req recordrelations.Request) (out []recordrelations.OverlayPathsRow, gaps []recordrelations.Incomplete, err error) {
	for _, res := range r.asked(filterOn(req, "overlay_id")) {
		task, err := r.task(res.JobID)
		if err != nil {
			return nil, nil, err
		}
		found := r.changesOf(ctx, task, res.CheckpointID)
		if !found.complete {
			gaps = append(gaps, unlisted(res.ResultID, 1))
		}
		for _, c := range found.changes {
			out = append(out, recordrelations.OverlayPathsRow{
				OverlayId: res.ResultID, WorkerId: res.WorkerID, RootId: c.RootID, Path: c.Rel,
				ChangeKind: string(c.Kind), RenamedFrom: stringPtr(c.RenamedFrom), Complete: flag(found.complete), RowUntrusted: true,
			})
		}
	}
	return out, gaps, nil
}

// resultChanges are the files a result changes. complete is false when the list may be short.
type resultChanges struct {
	changes  []session.ResultChange
	complete bool
}

// changesOf lists what the round that published a checkpoint changed.
func (r reader) changesOf(ctx context.Context, task *api.WorkerTask, round string) resultChanges {
	return once(r.statement.changes, task.ID+"\x00"+round, func() resultChanges {
		changes, complete := readChanges(ctx, task, r.rootsOf(task.ID), round)
		return resultChanges{changes, complete}
	})
}

// rootsOf are the roots a job's paths are spelled against.
func (r reader) rootsOf(jobID string) []projectroot.RootRef {
	if roots, ok := r.roots[jobID]; ok {
		return roots
	}
	return r.pending.Roots[jobID]
}

// readChanges reads a result's inventory. When the host cannot read it, the
// worker's change report names paths without saying how they changed, or
// whether it names them all. A path that fits no root is left out and the list
// is not complete.
func readChanges(ctx context.Context, task *api.WorkerTask, roots []projectroot.RootRef, round string) (changes []session.ResultChange, complete bool) {
	changes, ok, readErr := session.ResultChanges(ctx, task, roots, round)
	if readErr == nil && ok {
		placed := slices.DeleteFunc(slices.Clone(changes), func(c session.ResultChange) bool { return c.RootID == "" })
		return placed, len(placed) == len(changes)
	}
	changes = nil
	var reported []string
	if task.Result != nil && task.Result.ChangeReport != nil {
		reported = task.Result.ChangeReport.ChangedPaths
	}
	placed, _ := rooted(roots, reported)
	for _, p := range placed {
		changes = append(changes, session.ResultChange{RootID: p.RootID, Rel: p.Rel, Kind: session.ChangeUnknown})
	}
	if readErr != nil {
		slog.WarnContext(ctx, "read a result's stored changes", "job_id", task.ID, "error", readErr)
	}
	return changes, false
}

// rooted places reported paths under their roots. all is false when one fits none.
func rooted(roots []projectroot.RootRef, reported []string) (paths []overlayplan.Path, all bool) {
	resolved := overlayplan.ResolvePaths(roots, reported)
	paths = slices.DeleteFunc(slices.Clone(resolved), func(p overlayplan.Path) bool { return p.RootID == "" })
	return paths, len(paths) == len(resolved)
}

// planned is the coordinator's landing plan as one actor may see it.
type planned struct {
	overlayplan.Plan
	sight
	chat
}

// gaps marks what the plan decided from results without a full list of files.
// Any of them may overlap the actor's own. Another worker's is counted, never named.
func (p planned) gaps() (out []recordrelations.Incomplete) {
	if !slices.ContainsFunc(p.Entries, func(e overlayplan.Entry) bool { return p.owns(e.Handle) }) {
		return nil
	}
	others := 0
	for _, handle := range p.Partial {
		if p.owns(handle) {
			out = append(out, unlisted(handle, 1))
		} else {
			others++
		}
	}
	if others > 0 {
		out = append(out, unlisted("", others))
	}
	return out
}

// planned is a landing plan as the actor may see it. A coordinator sees every
// entry, a worker its own.
func (r reader) planned(plan overlayplan.Plan) (planned, error) {
	seen, err := r.sight()
	return planned{Plan: plan, sight: seen, chat: r.chat}, err
}

// workOutPlan works out the landing plan with how the results merge now.
func (r reader) workOutOpen(ctx context.Context) promotionstate.Open {
	open := r.promotion.WithStored(ctx, r.pending, r.promotion.PlanSources())
	if open.Unread != nil {
		slog.WarnContext(ctx, "plan from reported paths", "session_id", r.chat.coordinator, "error", open.Unread)
	}
	return open
}

func (r reader) workOutPlan(ctx context.Context) (planned, error) {
	if r.chat.coordinator == "" || r.pendingErr != nil {
		return planned{}, r.pendingErr
	}
	plan, err := r.promotion.Plan(ctx, r.open())
	if err != nil {
		return planned{}, err
	}
	return r.planned(plan)
}

func (r reader) overlayOverlaps(context.Context, recordrelations.Request) (out []recordrelations.OverlayOverlapsRow, gaps []recordrelations.Incomplete, err error) {
	if r.chat.coordinator == "" || r.pendingErr != nil {
		return nil, nil, r.pendingErr
	}
	plan, err := r.planned(r.open().Overlaps())
	if err != nil {
		return nil, nil, err
	}
	gaps = plan.gaps()
	for _, s := range plan.Shared {
		if s.RootID != "" && slices.ContainsFunc(s.Handles, plan.owns) {
			out = append(out, recordrelations.OverlayOverlapsRow{
				RootId: s.RootID, Path: s.Rel, OverlayCount: int64(len(s.Handles)), Complete: flag(len(gaps) == 0), RowUntrusted: true,
			})
		}
	}
	return out, gaps, nil
}

func (r reader) promotionOrder(ctx context.Context, req recordrelations.Request) (out []recordrelations.PromotionOrderRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan()
	if err != nil {
		return nil, nil, err
	}
	asked := filterOn(req, "overlay_id")
	for _, e := range plan.Entries {
		if !plan.owns(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		row := recordrelations.PromotionOrderRow{
			OverlayId: e.Handle, TaskId: stringPtr(e.JobID), OrderKind: stringPtr(string(e.Order)),
			Promotable: flag(e.Promotable), Reason: stringPtr(string(e.Waits())),
		}
		if e.Position > 0 {
			position := int64(e.Position)
			row.Position = &position
		}
		for column, handles := range map[**string][]string{&row.After: e.After, &row.Before: e.Before, &row.BlockedBy: e.BlockedBy} {
			if *column, err = plan.list(handles); err != nil {
				return nil, nil, err
			}
		}
		if !judged(ctx, e) {
			gaps = append(gaps, unlisted(e.Handle, 1))
		}
		out = append(out, row)
	}
	return out, append(gaps, plan.gaps()...), nil
}

func (r reader) overlayConflicts(ctx context.Context, req recordrelations.Request) (out []recordrelations.OverlayConflictsRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan()
	if err != nil {
		return nil, nil, err
	}
	asked := filterOn(req, "overlay_id")
	for _, e := range plan.Entries {
		if !plan.owns(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		rows, complete, err := r.merges(ctx, e)
		if err != nil {
			return nil, nil, err
		}
		if !complete {
			gaps = append(gaps, unlisted(e.Handle, 1))
		}
		out = append(out, rows...)
	}
	return out, gaps, nil
}

// judged reports whether the host could work out how a result merges.
func judged(ctx context.Context, e overlayplan.Entry) bool {
	if e.Unjudged != nil {
		slog.WarnContext(ctx, "judge how a result merges", "job_id", e.JobID, "error", e.Unjudged)
	}
	return e.Unjudged == nil
}

// merges is how each path a result changes merges now. A path that was judged has a
// row even when the result's list lacks it.
func (r reader) merges(ctx context.Context, e overlayplan.Entry) (out []recordrelations.OverlayConflictsRow, complete bool, err error) {
	task, err := r.task(e.JobID)
	if err != nil {
		return nil, false, err
	}
	listed := r.changesOf(ctx, task, r.chat.lineage.CheckpointOf(e.JobID))
	complete = listed.complete
	type path struct{ root, rel string }
	status := map[path]string{}
	for _, c := range listed.changes {
		status[path{c.RootID, c.Rel}] = StatusUnknown
	}
	for _, found := range []struct {
		status string
		paths  []string
	}{{StatusClean, e.CleanPaths}, {StatusUnknown, e.UncheckedPaths}, {StatusInvalidSyntax, e.BrokenPaths}, {StatusConflict, e.ConflictPaths}} {
		paths, all := rooted(r.rootsOf(e.JobID), found.paths)
		complete = complete && all
		for _, p := range paths {
			status[path{p.RootID, p.Rel}] = found.status
		}
	}
	complete = judged(ctx, e) && complete
	at := slices.SortedFunc(maps.Keys(status), func(a, b path) int {
		return cmp.Or(cmp.Compare(a.root, b.root), cmp.Compare(a.rel, b.rel))
	})
	for _, p := range at {
		out = append(out, recordrelations.OverlayConflictsRow{
			OverlayId: e.Handle, RootId: p.root, Path: p.rel, Status: status[p],
			Complete: flag(complete), RowUntrusted: true,
		})
	}
	return out, complete, nil
}

func jsonList(ids []string) (*string, error) {
	if ids == nil {
		ids = []string{}
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	s := string(raw)
	return &s, nil
}
