// Package resultrelations answers what workers' results change, contain and
// wait for: the overlay relations over pending and settled results, and the
// workspace relations over each worker's current lane. Every reader observes;
// none prepares a workspace or changes a file.
package resultrelations

import (
	"context"
	"database/sql"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// Tasks loads worker jobs.
type Tasks interface {
	ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
	ListBySession(ctx context.Context, projectID, sessionID string, status ...api.WorkerStatus) ([]api.WorkerTask, error)
}

// Promotion plans landings and tries them.
type Promotion interface {
	PlanSources() promotionstate.PlanSources
	Read(ctx context.Context, sessionID string, tasks []api.WorkerTask, from promotionstate.PlanSources) (promotionstate.Open, error)
	Overlaps(open promotionstate.Open) overlayplan.Plan
	Plan(ctx context.Context, open promotionstate.Open) (overlayplan.Plan, error)
	Compose(ctx context.Context, open promotionstate.Open, jobIDs []string) (promotionstate.Composed, error)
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
	// Lineage reads what each result of a chat carries through a snapshot.
	Lineage func(ctx context.Context, tx *sql.Tx, projectID, sessionID string) (*resultlineage.Lineage, error)
	// Roots are the roots a job's paths are spelled against, through a snapshot.
	Roots     func(ctx context.Context, tx *sql.Tx, task *api.WorkerTask) []projectroot.RootRef
	Promotion Promotion
}

// Check reports a source the host left out.
func (s Sources) Check() error {
	for name, missing := range map[string]bool{
		"snapshot": s.Snapshot == nil, "tasks": s.Tasks == nil, "workers": s.Workers == nil,
		"lineage": s.Lineage == nil,
		"roots":   s.Roots == nil, "promotion": s.Promotion == nil,
	} {
		if missing {
			return fmt.Errorf("result relations have no %s source", name)
		}
	}
	return nil
}

// Bind attaches the relations to readers for the session at top.
func Bind(readers *recordrelations.Readers, src Sources, top recordrelations.Topology) {
	r := reader{src: src, session: top.SessionID, isWorker: top.IsWorker}
	readers.OverlayPaths = bound(r, recorded(reader.overlayPaths))
	readers.OverlayOverlaps = bound(r, reader.overlayOverlaps)
	readers.PromotionOrder = bound(r, reader.promotionOrder)
	readers.OverlayConflicts = bound(r, reader.overlayConflicts)
	readers.ResultPreview = bound(r, reader.resultPreview)
	readers.Workspaces = bound(r, recorded(reader.workspaces))
	readers.WorkspaceOrigins = bound(r, recorded(reader.workspaceOrigins))
	readers.IncludedResults = bound(r, recorded(reader.includedResults))
}

// answer is the rows of one statement, with what it could not list. It is worked out
// once the snapshot is released, from the project's files as they are then.
type answer[Row any] func(ctx context.Context) ([]Row, []recordrelations.Incomplete, error)

// read takes from the snapshot what an answer needs of it.
type read[Row any] func(reader, context.Context, recordrelations.Request) (answer[Row], error)

// recorded is a read whose rows come from the records alone.
func recorded[Row any](from func(reader, context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error)) read[Row] {
	return func(r reader, ctx context.Context, req recordrelations.Request) (answer[Row], error) {
		rows, gaps, err := from(r, ctx, req)
		return func(context.Context) ([]Row, []recordrelations.Incomplete, error) { return rows, gaps, nil }, err
	}
}

func bound[Row any](r reader, from read[Row]) func(context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]Row, []recordrelations.Incomplete, error) {
		if r.session == "" {
			return nil, nil, nil
		}
		rest, err := inSnapshot(ctx, r, req, from)
		if err != nil {
			return nil, nil, err
		}
		return rest(ctx)
	}
}

func inSnapshot[Row any](ctx context.Context, r reader, req recordrelations.Request, from read[Row]) (answer[Row], error) {
	tx, release, err := r.src.Snapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("read results: %w", err)
	}
	defer release()
	r.tx, r.tasks = tx, r.src.Tasks(tx)
	return from(r, ctx, req)
}

// unlisted marks results the reader could not list, or not in full. The subject
// names a result the actor may see, or is empty.
func unlisted(subject string, count int) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: subject, Count: int64(count)}
}

// reader is one actor's view: a coordinator's workers, or a worker's own
// work. Every stored fact it reads comes from tx.
type reader struct {
	src      Sources
	session  string
	isWorker bool

	tx    *sql.Tx
	tasks Tasks
}

// results reads the actor's jobs whose rounds left changes under a result: the
// one asked for, or all of them.
func (r reader) results(ctx context.Context, asked filter) ([]workerrecords.ChangedResult, error) {
	rows, err := workerrecords.ReadChangedResultsTx(ctx, r.tx, r.session, r.isWorker)
	return slices.DeleteFunc(rows, func(row workerrecords.ChangedResult) bool { return !asked.wants(row.ResultID) }), err
}

func (r reader) roots(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef {
	return r.src.Roots(ctx, r.tx, task)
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
