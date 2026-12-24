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
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/workerroster"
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
	results, err := r.results(ctx, filterOn(req, "overlay_id"))
	if err != nil {
		return nil, nil, err
	}
	for _, res := range results {
		task, err := r.task(ctx, res.JobID)
		if err != nil {
			return nil, nil, err
		}
		changes, complete := r.changes(ctx, task, res.CheckpointID)
		if !complete {
			gaps = append(gaps, unlisted(res.ResultID, 1))
		}
		for _, c := range changes {
			out = append(out, recordrelations.OverlayPathsRow{
				OverlayId: res.ResultID, WorkerId: res.WorkerID, RootId: c.RootID, Path: c.Rel,
				ChangeKind: string(c.Kind), RenamedFrom: stringPtr(c.RenamedFrom), Complete: flag(complete), RowUntrusted: true,
			})
		}
	}
	return out, gaps, nil
}

// changes reads a result's inventory. When the host cannot read it, the
// worker's change report names paths without saying how they changed, or
// whether it names them all. A path that fits no root is left out and the list
// is not complete.
func (r reader) changes(ctx context.Context, task *api.WorkerTask, round string) (changes []session.ResultChange, complete bool) {
	roots := r.roots(ctx, task)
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
	// tasks are the chat's jobs, and from is where the plan read their results.
	tasks []api.WorkerTask
	from  promotionstate.PlanSources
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

// plan reads the landing plan. A coordinator sees every entry, a worker its own.
func (r reader) plan(ctx context.Context, files promotionstate.JudgedFiles) (planned, error) {
	c, err := r.chat(ctx)
	if err != nil || c.coordinator == "" {
		return planned{}, err
	}
	seen, err := r.sight(ctx, c)
	if err != nil {
		return planned{}, err
	}
	tasks, err := r.tasks.ListBySession(ctx, "", c.coordinator)
	if err != nil {
		return planned{}, err
	}
	from := r.src.Promotion.PlanSources()
	from.Lineage = func(context.Context, string, string) (*resultlineage.Lineage, error) { return c.lineage, nil }
	from.Roots = r.roots
	from.Results = func(ctx context.Context, sessionID string) (map[string]overlayplan.Result, error) {
		return workerroster.Results(ctx, r.src.Workers(r.tx), sessionID)
	}
	plan, unread, err := r.src.Promotion.Plan(ctx, c.coordinator, tasks, from, files)
	if err != nil {
		return planned{}, err
	}
	if unread != nil {
		slog.WarnContext(ctx, "plan from reported paths", "session_id", c.coordinator, "error", unread)
	}
	return planned{Plan: plan, sight: seen, chat: c, tasks: tasks, from: from}, nil
}

func (r reader) overlayOverlaps(ctx context.Context, _ recordrelations.Request) (out []recordrelations.OverlayOverlapsRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan(ctx, promotionstate.NoFiles)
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
	plan, err := r.plan(ctx, promotionstate.Landings)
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
		if !r.judged(ctx, e) {
			gaps = append(gaps, unlisted(e.Handle, 1))
		}
		out = append(out, row)
	}
	return out, append(gaps, plan.gaps()...), nil
}

func (r reader) overlayConflicts(ctx context.Context, req recordrelations.Request) (out []recordrelations.OverlayConflictsRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan(ctx, promotionstate.AllFiles)
	if err != nil {
		return nil, nil, err
	}
	asked := filterOn(req, "overlay_id")
	for _, e := range plan.Entries {
		if !plan.owns(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		rows, complete, err := r.conflicts(ctx, e, plan.lineage.CheckpointOf(e.JobID))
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
func (r reader) judged(ctx context.Context, e overlayplan.Entry) bool {
	if e.Unjudged != nil {
		slog.WarnContext(ctx, "judge how a result merges", "job_id", e.JobID, "error", e.Unjudged)
	}
	return e.Unjudged == nil
}

// conflicts is how each path a result changes merges now. A path that was
// judged has a row even when the result's list lacks it.
func (r reader) conflicts(ctx context.Context, e overlayplan.Entry, round string) (out []recordrelations.OverlayConflictsRow, complete bool, err error) {
	task, err := r.task(ctx, e.JobID)
	if err != nil {
		return nil, false, err
	}
	changes, complete := r.changes(ctx, task, round)
	type path struct{ root, rel string }
	status := map[path]string{}
	for _, c := range changes {
		status[path{c.RootID, c.Rel}] = StatusUnknown
	}
	roots := r.roots(ctx, task)
	clean, cleanPlaced := rooted(roots, e.CleanPaths)
	conflicting, conflictsPlaced := rooted(roots, e.ConflictPaths)
	complete = complete && cleanPlaced && conflictsPlaced && r.judged(ctx, e)
	for _, p := range clean {
		status[path{p.RootID, p.Rel}] = StatusClean
	}
	for _, p := range conflicting {
		status[path{p.RootID, p.Rel}] = StatusConflict
	}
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
