// Package resultrelations answers what workers' results change, contain and
// wait for: the overlay relations over pending and settled results, and the
// workspace relations over each worker's current lane. Every reader observes;
// none prepares a workspace or runs a preview.
package resultrelations

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Tasks loads worker jobs.
type Tasks interface {
	Get(jobID string) (*api.WorkerTask, bool)
	ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
}

// Sources are the host services the relations read.
type Sources struct {
	Database interface {
		BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
	}
	Tasks Tasks
	// Roots are the roots a job's paths are spelled against.
	Roots func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef
	// Plan is the host's landing plan over a session's tasks.
	Plan func(ctx context.Context, sessionID string, tasks []api.WorkerTask) (overlayplan.Plan, error)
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
		return read(r, ctx)
	}
}

// reader is one actor's view: a coordinator's workers, or a worker's own work.
type reader struct {
	src      Sources
	session  string
	isWorker bool
	denied   bool
}

func (r reader) inTx(ctx context.Context, read func(tx *sql.Tx) error) error {
	tx, err := r.src.Database.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("begin result relations read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return read(tx)
}

// results reads the actor's jobs whose rounds left changes under a result.
func (r reader) results(ctx context.Context) ([]workerrecords.WorkerResultRow, error) {
	var out []workerrecords.WorkerResultRow
	err := r.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := workerrecords.ReadWorkerResultsTx(ctx, tx, r.session, r.isWorker, "")
		for _, row := range rows {
			if row.ResultRef != "" {
				out = append(out, row)
			}
		}
		return err
	})
	return out, err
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
