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
	ReadRecords(ctx context.Context, sessionID string, tasks []api.WorkerTask, from promotionstate.PlanSources) (promotionstate.Open, error)
	WithStored(ctx context.Context, open promotionstate.Open, from promotionstate.PlanSources) promotionstate.Open
	Plan(ctx context.Context, open promotionstate.Open) (overlayplan.Plan, error)
	Compose(ctx context.Context, open promotionstate.Open, jobIDs []string) (promotionstate.Composed, error)
}

// Sources are the host services the relations read.
type Sources struct {
	// Snapshot opens a read transaction, and release ends it.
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
	r, now := source{Sources: src, session: top.SessionID, isWorker: top.IsWorker}, &statements{}
	readers.OverlayPaths = bound(r, now, reader.overlayPaths)
	readers.OverlayOverlaps = bound(r, now, reader.overlayOverlaps)
	readers.PromotionOrder = bound(r, now, reader.promotionOrder)
	readers.OverlayConflicts = bound(r, now, reader.overlayConflicts)
	readers.ResultPreview = bound(r, now, reader.resultPreview)
	readers.Workspaces = bound(r, now, reader.workspaces)
	readers.WorkspaceOrigins = bound(r, now, reader.workspaceOrigins)
	readers.IncludedResults = bound(r, now, reader.includedResults)
}

// read answers one request from what the reader's statement has read, with what it could not list.
type read[Row any] func(reader, context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error)

func bound[Row any](r source, now *statements, from read[Row]) func(context.Context, recordrelations.Request) ([]Row, []recordrelations.Incomplete, error) {
	return func(ctx context.Context, req recordrelations.Request) ([]Row, []recordrelations.Incomplete, error) {
		if r.session == "" {
			return nil, nil, nil
		}
		now.mu.Lock()
		defer now.mu.Unlock()
		at, err := now.read(ctx, r)
		if err != nil {
			return nil, nil, err
		}
		return from(at, ctx, req)
	}
}

// unlisted marks results the reader could not list, or not in full. The subject
// names a result the actor may see, or is empty.
func unlisted(subject string, count int) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonUnrecordedHistory, Subject: subject, Count: int64(count)}
}

// source is where one actor's statements read their records.
type source struct {
	Sources
	session  string
	isWorker bool
}

// reader is one actor's view: a coordinator's workers, or a worker's own
// work. Every stored fact it answers from is in its statement, and it holds no
// way back to the database.
type reader struct {
	session   string
	isWorker  bool
	promotion Promotion

	*statement
}

// asked are the actor's results with changes: the one a request names, or all of them.
func (r reader) asked(only filter) []workerrecords.ChangedResult {
	return slices.DeleteFunc(slices.Clone(r.results), func(row workerrecords.ChangedResult) bool { return !only.wants(row.ResultID) })
}

// task is the job of a recorded result.
func (r reader) task(jobID string) (*api.WorkerTask, error) {
	task := r.byID[jobID]
	if task == nil {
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
