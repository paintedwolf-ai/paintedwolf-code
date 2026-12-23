// Package resultrelations answers what workers' results change, contain and
// wait for: the overlay relations over pending and settled results, and the
// workspace relations over each worker's current lane. Every reader observes;
// none prepares a workspace or runs a preview.
package resultrelations

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Tasks loads worker jobs.
type Tasks interface {
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
	ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
}

// Promotion plans landings.
type Promotion interface {
	PlanSources() promotionstate.PlanSources
	Plan(ctx context.Context, sessionID string, tasks []api.WorkerTask, from promotionstate.PlanSources) (plan overlayplan.Plan, unread, err error)
}

// Sources are the host services the relations read.
type Sources struct {
	// Snapshot is the statement's view of the database, and what ends the
	// reader's use of it.
	Snapshot func(ctx context.Context) (tx *sql.Tx, release func(), err error)
	// Tasks reads jobs through a snapshot.
	Tasks func(tx *sql.Tx) Tasks
	// Workers reads workers' states through a snapshot.
	Workers func(tx *sql.Tx) workerops.Reader
	// Roots are the roots a job's paths are spelled against.
	Roots     func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef
	Promotion Promotion
	// Preview is the latest preview of a job's result; it never runs one.
	Preview func(ctx context.Context, task *api.WorkerTask) (worker.PreviewFindings, bool)
}

// Check reports a source the host left out.
func (s Sources) Check() error {
	for name, missing := range map[string]bool{
		"snapshot": s.Snapshot == nil, "tasks": s.Tasks == nil, "workers": s.Workers == nil,
		"roots": s.Roots == nil, "promotion": s.Promotion == nil, "preview": s.Preview == nil,
	} {
		if missing {
			return fmt.Errorf("result relations have no %s source", name)
		}
	}
	return nil
}

// Bind attaches the relations to readers for one actor.
func Bind(readers *recordrelations.Readers, src Sources, reach recordrelations.Reach) {
	r := reader{src: src, session: reach.Topology.SessionID, isWorker: reach.Topology.IsWorker, denied: !reach.AllowedKind(recordrelations.CoordinationKind)}
	readers.OverlayPaths = bound(r, reader.overlayPaths)
	readers.OverlayOverlaps = bound(r, reader.overlayOverlaps)
	readers.PromotionOrder = bound(r, reader.promotionOrder)
	readers.OverlayConflicts = bound(r, reader.overlayConflicts)
	readers.Workspaces = bound(r, reader.workspaces)
	readers.WorkspaceOrigins = bound(r, reader.workspaceOrigins)
	readers.IncludedResults = bound(r, reader.includedResults)
}

func bound[Row any](r reader, read func(reader, context.Context, recordrelations.Request) ([]Row, error)) func(context.Context, recordrelations.Request) ([]Row, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]Row, error) {
		if r.denied || r.session == "" {
			return nil, nil
		}
		tx, release, err := r.src.Snapshot(ctx)
		if err != nil {
			return nil, fmt.Errorf("read results: %w", err)
		}
		defer release()
		at := r
		at.tx, at.tasks = tx, r.src.Tasks(tx)
		return read(at, ctx, req)
	}
}

// reader is one actor's view: a coordinator's workers, or a worker's own
// work. Every stored fact it reads comes from tx.
type reader struct {
	src      Sources
	session  string
	isWorker bool
	denied   bool

	tx    *sql.Tx
	tasks Tasks
}

// results reads the actor's jobs whose rounds left changes under a result: the
// one asked for, or all of them.
func (r reader) results(ctx context.Context, asked filter) ([]workerrecords.WorkerResultRow, error) {
	rows, err := workerrecords.ReadWorkerResultsTx(ctx, r.tx, r.session, r.isWorker, "")
	return slices.DeleteFunc(rows, func(row workerrecords.WorkerResultRow) bool {
		return row.ResultRef == "" || !asked.wants(row.ResultRef)
	}), err
}

// task loads the job of a recorded result.
func (r reader) task(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	task, ok, err := r.tasks.ReadTask(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("read job %s: %w", jobID, err)
	}
	if !ok || task == nil {
		return nil, fmt.Errorf("job %s has a result and no record", jobID)
	}
	return task, nil
}

// filter is the one value a statement asks for in a column, when it names one.
type filter struct {
	value string
	set   bool
}

func filterOn(req recordrelations.Request, column string) filter {
	value, set := req.Equal[column].(string)
	return filter{value, set}
}

func (f filter) wants(value string) bool { return !f.set || f.value == value }

func stringPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
