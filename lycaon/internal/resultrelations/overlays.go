package resultrelations

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/lycaon/lycaon/internal/db"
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

func (r reader) overlayPaths(ctx context.Context) ([]recordrelations.OverlayPathsRow, error) {
	results, err := r.results(ctx)
	if err != nil {
		return nil, err
	}
	var out []recordrelations.OverlayPathsRow
	for _, res := range results {
		task, ok := r.tasks.Get(res.JobID)
		if !ok || task == nil {
			continue
		}
		changes, complete := r.changes(ctx, task)
		for _, c := range changes {
			out = append(out, recordrelations.OverlayPathsRow{
				OverlayId: res.ResultRef, WorkerId: res.WorkerID, RootId: c.RootID, Path: c.Rel,
				ChangeKind: string(c.Kind), RenamedFrom: stringPtr(c.RenamedFrom), Complete: flag(complete), RowUntrusted: true,
			})
		}
	}
	return out, nil
}

// changes reads a result's inventory. When the host no longer holds it, the
// worker's change report names paths without saying how they changed, or
// whether it names them all.
func (r reader) changes(ctx context.Context, task *api.WorkerTask) (changes []session.ResultChange, complete bool) {
	roots := r.src.Roots(ctx, task)
	changes, ok, err := session.ResultChanges(ctx, task, roots)
	if err == nil && ok {
		return changes, true
	}
	if err != nil {
		slog.WarnContext(ctx, "read a result's stored changes", "job_id", task.ID, "error", err)
	}
	if task.Result == nil || task.Result.ChangeReport == nil {
		return nil, false
	}
	changes = nil
	for _, p := range overlayplan.ResolvePaths(roots, task.Result.ChangeReport.ChangedPaths) {
		changes = append(changes, session.ResultChange{RootID: p.RootID, Rel: p.Rel, Kind: session.ChangeUnknown})
	}
	return changes, false
}

// plan is the coordinator's landing plan. own reports the entries the actor
// may see: every one for the coordinator, its own for a worker.
func (r reader) plan(ctx context.Context) (plan overlayplan.Plan, own func(handle string) bool, err error) {
	coordinator, err := workerrecords.CoordinatorSessionTx(ctx, r.tx, r.session, r.isWorker)
	if err != nil || coordinator == "" {
		return overlayplan.Plan{}, nil, err
	}
	mine := map[string]bool{}
	if r.isWorker {
		results, err := r.results(ctx)
		if err != nil {
			return overlayplan.Plan{}, nil, err
		}
		for _, res := range results {
			mine[res.ResultRef] = true
		}
	}
	tasks, err := r.tasks.ListBySession(ctx, "", coordinator)
	if err != nil {
		return overlayplan.Plan{}, nil, err
	}
	from := r.src.Promotion.PlanSources()
	from.Lookup = r.tasks.Get
	from.Latest = func(ctx context.Context, sessionID string) (map[string]overlayplan.LatestResult, error) {
		return workerroster.LatestResults(ctx, workerrecords.New(db.InSnapshot(r.tx)), sessionID)
	}
	plan, err = r.src.Promotion.Plan(ctx, coordinator, tasks, from)
	return plan, func(handle string) bool { return !r.isWorker || mine[handle] }, err
}

func (r reader) overlayOverlaps(ctx context.Context) ([]recordrelations.OverlayOverlapsRow, error) {
	plan, own, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	var out []recordrelations.OverlayOverlapsRow
	for _, s := range plan.Shared {
		for _, handle := range s.Handles {
			if own(handle) {
				out = append(out, recordrelations.OverlayOverlapsRow{
					RootId: s.RootID, Path: s.Rel, OverlayCount: int64(len(s.Handles)), RowUntrusted: true,
				})
				break
			}
		}
	}
	return out, nil
}

func (r reader) promotionOrder(ctx context.Context) ([]recordrelations.PromotionOrderRow, error) {
	plan, own, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	var out []recordrelations.PromotionOrderRow
	for _, e := range plan.Entries {
		if !own(e.Handle) {
			continue
		}
		row := recordrelations.PromotionOrderRow{
			OverlayId: e.Handle, TaskId: stringPtr(e.JobID), OrderKind: stringPtr(string(e.Order)), Promotable: flag(e.Promotable()),
		}
		if e.Position > 0 {
			position := int64(e.Position)
			row.Position = &position
		}
		// A worker learns its own place, never which other results shape it.
		if !r.isWorker {
			if row.After, err = jsonList(e.After); err != nil {
				return nil, err
			}
			if row.BlockedBy, err = jsonList(e.BlockedBy); err != nil {
				return nil, err
			}
		}
		out = append(out, row)
	}
	return out, nil
}

func (r reader) overlayConflicts(ctx context.Context) ([]recordrelations.OverlayConflictsRow, error) {
	plan, own, err := r.plan(ctx)
	if err != nil {
		return nil, err
	}
	var out []recordrelations.OverlayConflictsRow
	for _, e := range plan.Entries {
		task, ok := r.tasks.Get(e.JobID)
		if !own(e.Handle) || !ok || task == nil {
			continue
		}
		found, previewed := r.src.Preview(ctx, task)
		state := PreviewNeverComputed
		status := map[[2]string]string{}
		if previewed {
			state = PreviewStale
		}
		if found.Current {
			state = PreviewCurrent
			roots := r.src.Roots(ctx, task)
			for _, p := range overlayplan.ResolvePaths(roots, found.Clean) {
				status[[2]string{p.RootID, p.Rel}] = StatusClean
			}
			for _, p := range overlayplan.ResolvePaths(roots, found.Conflict) {
				status[[2]string{p.RootID, p.Rel}] = StatusConflict
			}
		}
		changes, _ := r.changes(ctx, task)
		for _, c := range changes {
			row := recordrelations.OverlayConflictsRow{
				OverlayId: e.Handle, RootId: c.RootID, Path: c.Rel, Status: StatusUnknown,
				Preview: state, PreviewId: stringPtr(found.ID), RowUntrusted: true,
			}
			if s := status[[2]string{c.RootID, c.Rel}]; s != "" {
				row.Status = s
			}
			out = append(out, row)
		}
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
