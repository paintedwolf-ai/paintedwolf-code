package resultrelations

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// Values of overlay_conflicts.status.
const (
	StatusConflict = "conflict"
	StatusClean    = "clean"
	StatusUnknown  = "unknown"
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
		changes, complete, err := r.changes(ctx, task)
		if err != nil {
			return nil, nil, err
		}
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
// whether it names them all. A failed read with no report is an error: no rows
// would say the result changed nothing. A path that fits no root is left out
// and the list is not complete.
func (r reader) changes(ctx context.Context, task *api.WorkerTask) (changes []session.ResultChange, complete bool, err error) {
	roots := r.src.Roots(ctx, task)
	changes, ok, readErr := session.ResultChanges(ctx, task, roots)
	if readErr == nil && ok {
		placed := slices.DeleteFunc(slices.Clone(changes), func(c session.ResultChange) bool { return c.RootID == "" })
		return placed, len(placed) == len(changes), nil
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
		if len(reported) == 0 {
			return nil, false, fmt.Errorf("read what job %s changed: %w", task.ID, readErr)
		}
		slog.WarnContext(ctx, "read a result's stored changes", "job_id", task.ID, "error", readErr)
	}
	return changes, false, nil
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
	own func(handle string) bool
}

// gaps marks what the plan decided from results without a full list of files.
// Any of them may overlap the actor's own. Another worker's is counted, never named.
func (p planned) gaps() (out []recordrelations.Incomplete) {
	if !slices.ContainsFunc(p.Entries, func(e overlayplan.Entry) bool { return p.own(e.Handle) }) {
		return nil
	}
	others := 0
	for _, handle := range p.Partial {
		if p.own(handle) {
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
func (r reader) plan(ctx context.Context) (planned, error) {
	coordinator, err := workerrecords.CoordinatorSessionTx(ctx, r.tx, r.session, r.isWorker)
	if err != nil || coordinator == "" {
		return planned{}, err
	}
	mine := map[string]bool{}
	if r.isWorker {
		results, err := r.results(ctx, filter{})
		if err != nil {
			return planned{}, err
		}
		for _, res := range results {
			mine[res.ResultID] = true
		}
	}
	tasks, err := r.tasks.ListBySession(ctx, "", coordinator)
	if err != nil {
		return planned{}, err
	}
	from := r.src.Promotion.PlanSources()
	// A base the host failed to read is not one that does not exist.
	var lookupErr error
	from.Lookup = func(jobID string) (*api.WorkerTask, bool) {
		task, ok, err := r.tasks.ReadTask(ctx, jobID)
		lookupErr = errors.Join(lookupErr, err)
		return task, ok
	}
	from.Results = func(ctx context.Context, sessionID string) (map[string]overlayplan.Result, error) {
		return workerroster.Results(ctx, r.src.Workers(r.tx), sessionID)
	}
	plan, unread, err := r.src.Promotion.Plan(ctx, coordinator, tasks, from)
	if err = errors.Join(err, lookupErr); err != nil {
		return planned{}, err
	}
	if unread != nil {
		slog.WarnContext(ctx, "plan from reported paths", "session_id", coordinator, "error", unread)
	}
	return planned{Plan: plan, own: func(handle string) bool { return !r.isWorker || mine[handle] }}, nil
}

func (r reader) overlayOverlaps(ctx context.Context, _ recordrelations.Request) (out []recordrelations.OverlayOverlapsRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan(ctx)
	if err != nil {
		return nil, nil, err
	}
	for _, s := range plan.Shared {
		if s.RootID != "" && slices.ContainsFunc(s.Handles, plan.own) {
			out = append(out, recordrelations.OverlayOverlapsRow{
				RootId: s.RootID, Path: s.Rel, OverlayCount: int64(len(s.Handles)), RowUntrusted: true,
			})
		}
	}
	return out, plan.gaps(), nil
}

func (r reader) promotionOrder(ctx context.Context, req recordrelations.Request) (out []recordrelations.PromotionOrderRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan(ctx)
	if err != nil {
		return nil, nil, err
	}
	asked := filterOn(req, "overlay_id")
	for _, e := range plan.Entries {
		if !plan.own(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		row := recordrelations.PromotionOrderRow{
			OverlayId: e.Handle, TaskId: stringPtr(e.JobID), OrderKind: stringPtr(string(e.Order)),
			Promotable: flag(e.Promotable), Reason: stringPtr(string(e.Reason)), Preview: string(e.Preview),
		}
		if e.Position > 0 {
			position := int64(e.Position)
			row.Position = &position
		}
		// A worker learns its own place, never which other results shape it.
		if !r.isWorker {
			for column, handles := range map[**string][]string{&row.After: e.After, &row.Before: e.Before, &row.BlockedBy: e.BlockedBy} {
				if *column, err = jsonList(handles); err != nil {
					return nil, nil, err
				}
			}
		}
		out = append(out, row)
	}
	return out, plan.gaps(), nil
}

func (r reader) overlayConflicts(ctx context.Context, req recordrelations.Request) (out []recordrelations.OverlayConflictsRow, gaps []recordrelations.Incomplete, err error) {
	plan, err := r.plan(ctx)
	if err != nil {
		return nil, nil, err
	}
	asked := filterOn(req, "overlay_id")
	for _, e := range plan.Entries {
		if !plan.own(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		rows, complete, err := r.conflicts(ctx, e)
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

// conflicts is what a result's latest preview says of each path it changes. A
// path the preview judged has a row even when the result's list lacks it.
func (r reader) conflicts(ctx context.Context, e overlayplan.Entry) (out []recordrelations.OverlayConflictsRow, complete bool, err error) {
	task, err := r.task(ctx, e.JobID)
	if err != nil {
		return nil, false, err
	}
	changes, complete, err := r.changes(ctx, task)
	if err != nil {
		return nil, false, err
	}
	type path struct{ root, rel string }
	status := map[path]string{}
	for _, c := range changes {
		status[path{c.RootID, c.Rel}] = StatusUnknown
	}
	roots := r.src.Roots(ctx, task)
	clean, cleanPlaced := rooted(roots, e.CleanPaths)
	conflicting, conflictsPlaced := rooted(roots, e.ConflictPaths)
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
			Preview: string(e.Preview), PreviewId: stringPtr(e.PreviewID), RowUntrusted: true,
		})
	}
	return out, complete && cleanPlaced && conflictsPlaced, nil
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
