package resultrelations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/resultlineage"
	"github.com/lycaon/lycaon/internal/session/promotionstate"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/pkg/api"
)

// records are what the relations need of the database, all of one moment.
type records struct {
	// project is the project of the actor's session.
	project string
	// results are the actor's results whose rounds left changes.
	results []workerrecords.ChangedResult
	// lanes are the workspaces of the actor's workers, or a worker's own.
	lanes []workerrecords.Lane
	chat  chat
	// jobs are the jobs of the chat, and byID also those that only a result or a lane names.
	jobs []api.WorkerTask
	byID map[string]*api.WorkerTask
	// roots are the roots of the jobs with results, and projectRoots those of the project.
	roots        map[string][]projectroot.RootRef
	projectRoots []projectroot.RootRef
	// pending is what the records say of the results that a landing plan rests on.
	// Only the relations over it need it.
	pending    promotionstate.Open
	pendingErr error
}

// statement is what one SQL statement answers from, whichever relations it reads and however often:
// the records, and what is worked out from them once the transaction has ended.
type statement struct {
	records
	// open is pending with the files that the stored results changed.
	open             func() promotionstate.Open
	plan             func() (planned, error)
	sight            func() (sight, error)
	projectWorkspace func() (recordrelations.WorkspacesRow, error)

	origins map[string]lineOf
	states  map[string]laneState
	changes map[string]resultChanges
}

// once returns what the statement knows under key, and works it out the first time.
func once[T any](known map[string]T, key string, work func() T) T {
	value, ok := known[key]
	if !ok {
		value = work()
		known[key] = value
	}
	return value
}

// statements holds what the current statement reads. One reader works at a time.
type statements struct {
	mu    sync.Mutex
	scope *recordrelations.StatementScope
	now   *statement
}

// read answers from what the statement of ctx has read, or reads it. A read outside a statement
// shares nothing.
func (s *statements) read(ctx context.Context, from source) (reader, error) {
	r := reader{session: from.session, isWorker: from.isWorker, promotion: from.Promotion}
	scope := recordrelations.StatementScopeFrom(ctx)
	if scope == nil || s.now == nil || s.scope != scope {
		held, err := from.load(ctx)
		if err != nil {
			return reader{}, fmt.Errorf("read results: %w", err)
		}
		s.scope, s.now = scope, &statement{
			records: held,
			origins: map[string]lineOf{}, states: map[string]laneState{}, changes: map[string]resultChanges{},
		}
		r.statement = s.now
		s.now.open = sync.OnceValue(func() promotionstate.Open { return r.workOutOpen(ctx) })
		s.now.plan = sync.OnceValues(func() (planned, error) { return r.workOutPlan(ctx) })
		s.now.sight = sync.OnceValues(func() (sight, error) { return r.workOutSight(ctx) })
		s.now.projectWorkspace = sync.OnceValues(func() (recordrelations.WorkspacesRow, error) { return r.readProjectWorkspace(ctx) })
	}
	r.statement = s.now
	return r, nil
}

// load reads the records in one transaction.
func (r source) load(ctx context.Context) (out records, err error) {
	tx, release, err := r.Snapshot(ctx)
	if err != nil {
		return records{}, err
	}
	defer release()
	if out.project, err = projectOf(ctx, tx, r.session); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return records{}, err
	}
	if out.results, err = workerrecords.ReadChangedResultsTx(ctx, tx, r.session, r.isWorker); err != nil {
		return records{}, err
	}
	if out.lanes, err = workerrecords.ReadLanesTx(ctx, tx, r.session, r.isWorker); err != nil {
		return records{}, err
	}
	if out.chat, err = r.loadChat(ctx, tx); err != nil {
		return records{}, err
	}
	tasks := r.Tasks(tx)
	if coordinator := out.chat.coordinator; coordinator != "" {
		if out.jobs, err = tasks.ListBySession(ctx, "", coordinator); err != nil {
			return records{}, fmt.Errorf("read the chat's jobs: %w", err)
		}
	}
	out.byID = make(map[string]*api.WorkerTask, len(out.jobs))
	for i := range out.jobs {
		out.byID[out.jobs[i].ID] = &out.jobs[i]
	}
	named := make([]string, 0, len(out.results)+2*len(out.lanes))
	for _, res := range out.results {
		named = append(named, res.JobID)
	}
	for _, lane := range out.lanes {
		named = append(named, lane.JobID, lane.LatestJobID)
	}
	for _, id := range named {
		if _, known := out.byID[id]; known || strings.TrimSpace(id) == "" {
			continue
		}
		task, ok, err := tasks.ReadTask(ctx, id)
		if err != nil {
			return records{}, fmt.Errorf("read job %s: %w", id, err)
		}
		if ok && task != nil {
			out.byID[id] = task
		}
	}
	roots := func(ctx context.Context, task *api.WorkerTask) []projectroot.RootRef { return r.Roots(ctx, tx, task) }
	out.roots = map[string][]projectroot.RootRef{}
	for _, res := range out.results {
		if task := out.byID[res.JobID]; task != nil {
			out.roots[task.ID] = roots(ctx, task)
		}
	}
	if out.project != "" {
		out.projectRoots = roots(ctx, &api.WorkerTask{ProjectID: out.project})
	}
	if coordinator := out.chat.coordinator; coordinator != "" {
		from := r.Promotion.PlanSources()
		from.Roots = roots
		from.Lineage = func(context.Context, string, string) (*resultlineage.Lineage, error) { return out.chat.lineage, nil }
		from.Results = func(ctx context.Context, sessionID string) (map[string]overlayplan.Result, error) {
			return workerroster.Results(ctx, r.Workers(tx), sessionID)
		}
		out.pending, out.pendingErr = r.Promotion.ReadRecords(ctx, coordinator, out.jobs, from)
	}
	return out, nil
}

func projectOf(ctx context.Context, tx *sql.Tx, sessionID string) (string, error) {
	var project string
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM sessions WHERE id = ?`, sessionID).Scan(&project); err != nil {
		return "", fmt.Errorf("read the session's project: %w", err)
	}
	return project, nil
}
