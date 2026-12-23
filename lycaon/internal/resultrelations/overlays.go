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
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// Values of overlay_conflicts.status and overlay_conflicts.preview.
const (
	StatusConflict = "conflict"
	StatusClean    = "clean"
	StatusUnknown  = "unknown"

	PreviewCurrent       = "current"
	PreviewStale         = "stale"
	PreviewNeverComputed = "never_computed"
)

func (r reader) overlayPaths(ctx context.Context, req recordrelations.Request) ([]recordrelations.OverlayPathsRow, error) {
	results, err := r.results(ctx, filterOn(req, "overlay_id"))
	if err != nil {
		return nil, err
	}
	var out []recordrelations.OverlayPathsRow
	for _, res := range results {
		task, err := r.task(ctx, res.JobID)
		if err != nil {
			return nil, err
		}
		changes, complete, err := r.changes(ctx, task)
		if err != nil {
			return nil, err
		}
		for _, c := range changes {
			out = append(out, recordrelations.OverlayPathsRow{
				OverlayId: res.ResultRef, WorkerId: res.WorkerID, RootId: c.RootID, Path: c.Rel,
				ChangeKind: string(c.Kind), RenamedFrom: stringPtr(c.RenamedFrom), Complete: flag(complete), RowUntrusted: true,
			})
		}
	}
	return out, nil
}

// changes reads a result's inventory. When the host cannot read it, the
// worker's change report names paths without saying how they changed, or
// whether it names them all. A failed read with no report is an error: no rows
// would say the result changed nothing.
func (r reader) changes(ctx context.Context, task *api.WorkerTask) (changes []session.ResultChange, complete bool, err error) {
	roots := r.src.Roots(ctx, task)
	changes, ok, readErr := session.ResultChanges(ctx, task, roots)
	if readErr == nil && ok {
		return changes, true, nil
	}
	changes = nil
	if task.Result != nil && task.Result.ChangeReport != nil {
		for _, p := range overlayplan.ResolvePaths(roots, task.Result.ChangeReport.ChangedPaths) {
			changes = append(changes, session.ResultChange{RootID: p.RootID, Rel: p.Rel, Kind: session.ChangeUnknown})
		}
	}
	if readErr != nil {
		if len(changes) == 0 {
			return nil, false, fmt.Errorf("read what job %s changed: %w", task.ID, readErr)
		}
		slog.WarnContext(ctx, "read a result's stored changes", "job_id", task.ID, "error", readErr)
	}
	return changes, false, nil
}

// planned is the coordinator's landing plan as one actor may see it.
type planned struct {
	overlayplan.Plan
	// unread joins the stored results the host could not read.
	unread error
	own    func(handle string) bool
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
			mine[res.ResultRef] = true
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
	return planned{Plan: plan, unread: unread, own: func(handle string) bool { return !r.isWorker || mine[handle] }}, nil
}

func (r reader) overlayOverlaps(ctx context.Context, _ recordrelations.Request) ([]recordrelations.OverlayOverlapsRow, error) {
	plan, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	if plan.unread != nil {
		return nil, plan.unread
	}
	var out []recordrelations.OverlayOverlapsRow
	for _, s := range plan.Shared {
		if slices.ContainsFunc(s.Handles, plan.own) {
			out = append(out, recordrelations.OverlayOverlapsRow{
				RootId: s.RootID, Path: s.Rel, OverlayCount: int64(len(s.Handles)), RowUntrusted: true,
			})
		}
	}
	return out, nil
}

func (r reader) promotionOrder(ctx context.Context, req recordrelations.Request) ([]recordrelations.PromotionOrderRow, error) {
	plan, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	asked := filterOn(req, "overlay_id")
	var out []recordrelations.PromotionOrderRow
	for _, e := range plan.Entries {
		if !plan.own(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		row := recordrelations.PromotionOrderRow{
			OverlayId: e.Handle, TaskId: stringPtr(e.JobID), OrderKind: stringPtr(string(e.Order)),
			Promotable: flag(e.Promotable), Reason: stringPtr(string(e.Reason)),
		}
		if e.Position > 0 {
			position := int64(e.Position)
			row.Position = &position
		}
		// A worker learns its own place, never which other results shape it.
		if !r.isWorker {
			for column, handles := range map[**string][]string{&row.After: e.After, &row.Before: e.Before, &row.BlockedBy: e.BlockedBy} {
				if *column, err = jsonList(handles); err != nil {
					return nil, err
				}
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (r reader) overlayConflicts(ctx context.Context, req recordrelations.Request) ([]recordrelations.OverlayConflictsRow, error) {
	plan, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	asked := filterOn(req, "overlay_id")
	var out []recordrelations.OverlayConflictsRow
	for _, e := range plan.Entries {
		if !plan.own(e.Handle) || !asked.wants(e.Handle) {
			continue
		}
		rows, err := r.conflicts(ctx, e)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// conflicts is what a result's latest preview says of each path it changes. A
// path the preview judged has a row even when the result's list lacks it.
func (r reader) conflicts(ctx context.Context, e overlayplan.Entry) ([]recordrelations.OverlayConflictsRow, error) {
	task, err := r.task(ctx, e.JobID)
	if err != nil {
		return nil, err
	}
	changes, _, err := r.changes(ctx, task)
	if err != nil {
		return nil, err
	}
	type path struct{ root, rel string }
	status := map[path]string{}
	for _, c := range changes {
		status[path{c.RootID, c.Rel}] = StatusUnknown
	}
	found, previewed := r.src.Preview(ctx, task)
	state := PreviewNeverComputed
	if previewed {
		state = PreviewStale
	}
	if found.Current {
		state = PreviewCurrent
		roots := r.src.Roots(ctx, task)
		for _, p := range overlayplan.ResolvePaths(roots, found.Clean) {
			status[path{p.RootID, p.Rel}] = StatusClean
		}
		for _, p := range overlayplan.ResolvePaths(roots, found.Conflict) {
			status[path{p.RootID, p.Rel}] = StatusConflict
		}
	}
	at := slices.SortedFunc(maps.Keys(status), func(a, b path) int {
		return cmp.Or(cmp.Compare(a.root, b.root), cmp.Compare(a.rel, b.rel))
	})
	out := make([]recordrelations.OverlayConflictsRow, 0, len(at))
	for _, p := range at {
		out = append(out, recordrelations.OverlayConflictsRow{
			OverlayId: e.Handle, RootId: p.root, Path: p.rel, Status: status[p],
			Preview: state, PreviewId: stringPtr(found.ID), RowUntrusted: true,
		})
	}
	return out, nil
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
