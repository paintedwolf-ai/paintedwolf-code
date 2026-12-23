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
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Tasks loads worker jobs.
type Tasks interface {
	Get(jobID string) (*api.WorkerTask, bool)
	ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
}

// Promotion plans landings.
type Promotion interface {
	PlanSources() promotionstate.PlanSources
	Plan(ctx context.Context, sessionID string, tasks []api.WorkerTask, from promotionstate.PlanSources) (overlayplan.Plan, error)
}

// Sources are the host services the relations read.
type Sources struct {
	// Snapshot is the statement's view of the database, and what ends the
	// reader's use of it.
	Snapshot func(ctx context.Context) (tx *sql.Tx, release func(), err error)
	// Tasks reads jobs through a snapshot.
	Tasks func(tx *sql.Tx) Tasks
	// Roots are the roots a job's paths are spelled against.
	Roots     func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef
	Promotion Promotion
	// Preview is the latest preview of a job's result; it never runs one.
	Preview func(ctx context.Context, task *api.WorkerTask) (worker.PreviewFindings, bool)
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

func bound[Row any](r reader, read func(reader, context.Context) ([]Row, error)) func(context.Context, recordrelations.Request) ([]Row, error) {
	return func(ctx context.Context, _ recordrelations.Request) ([]Row, error) {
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
		return read(at, ctx)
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

// results reads the actor's jobs whose rounds left changes under a result.
func (r reader) results(ctx context.Context) ([]workerrecords.WorkerResultRow, error) {
	rows, err := workerrecords.ReadWorkerResultsTx(ctx, r.tx, r.session, r.isWorker, "")
	return slices.DeleteFunc(rows, func(row workerrecords.WorkerResultRow) bool { return row.ResultRef == "" }), err
}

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
