package worker

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	"github.com/lycaon/lycaon/pkg/api"
)

// MaxSessionPageSize bounds one worker history read, including direct queue calls.
const MaxSessionPageSize = 500

var ErrInvalidPageLimit = errors.New("worker page limit must be between 1 and 500")

type SessionPageQuery struct {
	ProjectID, SessionID, Cursor string
	Status                       api.WorkerStatus
	Family                       bool
	Limit                        int
}

type SessionPage struct {
	Workers    []api.WorkerTask
	NextCursor string
}

type sessionWorkerPosition struct {
	Before    time.Time `json:"before"`
	CreatedAt time.Time `json:"created_at"`
	ID        string    `json:"id"`
}

var sessionWorkerPages = pagecursor.For[sessionWorkerPosition]("session_workers")

func (q SessionPageQuery) scope() string {
	mode := "direct"
	if q.Family {
		mode = "family"
	}
	return pagecursor.Scope(q.ProjectID, q.SessionID, string(q.Status), mode)
}

func (q SessionPageQuery) position() (sessionWorkerPosition, error) {
	if q.Cursor == "" {
		return sessionWorkerPosition{Before: time.Now().UTC()}, nil
	}
	p, err := sessionWorkerPages.Decode(q.Cursor, q.scope())
	if err != nil {
		return p, err
	}
	if p.Before.IsZero() || p.CreatedAt.IsZero() || p.ID == "" || p.CreatedAt.After(p.Before) {
		return p, pagecursor.ErrInvalid
	}
	return p, nil
}

func (q SessionPageQuery) page(tasks []api.WorkerTask, p sessionWorkerPosition) (SessionPage, error) {
	page := SessionPage{Workers: tasks}
	if page.Workers == nil {
		page.Workers = []api.WorkerTask{}
	}
	if len(tasks) <= q.Limit {
		return page, nil
	}
	page.Workers = tasks[:q.Limit]
	last := page.Workers[len(page.Workers)-1]
	p.CreatedAt, p.ID = last.CreatedAt, last.ID
	var err error
	page.NextCursor, err = sessionWorkerPages.Encode(q.scope(), p)
	return page, err
}

func (r *TaskReads) ListSessionPage(ctx context.Context, query SessionPageQuery) (SessionPage, error) {
	if query.Limit < 1 || query.Limit > MaxSessionPageSize {
		return SessionPage{}, ErrInvalidPageLimit
	}
	p, err := query.position()
	if err != nil {
		return SessionPage{}, err
	}
	var rootSessionID string
	if query.Family {
		rootSessionID, err = resolveRootSessionID(ctx, r.store.queries, query.SessionID)
		if err != nil {
			return SessionPage{}, err
		}
	}
	fetchLimit := query.Limit + 1
	beforeCreatedAt := timelayout.Format(p.Before)
	afterCreatedAt := timelayout.Format(p.CreatedAt)
	afterID := p.ID
	tasks := make([]api.WorkerTask, 0, fetchLimit)
	var parentNames map[string]string
	for len(tasks) < fetchLimit {
		var rows []db.WorkerJobs
		if query.Family {
			rows, err = r.store.queries.ListSessionFamilyWorkerPage(ctx, db.ListSessionFamilyWorkerPageParams{
				ProjectID: query.ProjectID, RootSessionID: rootSessionID,
				Status: string(query.Status), BeforeCreatedAt: beforeCreatedAt,
				AfterCreatedAt: afterCreatedAt, AfterID: afterID, PageLimit: int64(fetchLimit),
			})
		} else {
			rows, err = r.store.queries.ListSessionWorkerPage(ctx, db.ListSessionWorkerPageParams{
				ProjectID: query.ProjectID, ParentSessionID: db.NullString(query.SessionID),
				Status: string(query.Status), BeforeCreatedAt: beforeCreatedAt,
				AfterCreatedAt: afterCreatedAt, AfterID: afterID, PageLimit: int64(fetchLimit),
			})
		}
		if err != nil {
			return SessionPage{}, err
		}
		for _, row := range rows {
			task, err := r.store.jobs.FromRow(ctx, r.store.db, row)
			readable, damaged, readErr := jobstate.ReadableTask(task, err)
			if readErr != nil {
				return SessionPage{}, readErr
			}
			if damaged {
				r.store.damaged.LeaveOut(ctx, readable.ID, "a worker job on the session page cannot be read and is left out until it is repaired",
					"job_id", readable.ID, "error", err)
				continue
			}
			r.store.damaged.Read(row.ID)
			if query.Family && task.ParentSessionID != "" && task.ParentSessionID != rootSessionID {
				if parentNames == nil {
					parentNames = make(map[string]string)
				}
				name, ok := parentNames[task.ParentSessionID]
				if !ok {
					name, err = lookupParentWorkerName(ctx, r.store.queries, task.ParentSessionID)
					if err != nil {
						return SessionPage{}, err
					}
					parentNames[task.ParentSessionID] = name
				}
				task.ParentWorkerName = name
			}
			tasks = append(tasks, *task)
			if len(tasks) >= fetchLimit {
				break
			}
		}
		if len(rows) < fetchLimit {
			break
		}
		lastRow := rows[len(rows)-1]
		afterCreatedAt = lastRow.CreatedAt
		afterID = lastRow.ID
	}
	r.branches.decorateWorkspacePreparations(tasks)
	return query.page(tasks, p)
}

func resolveRootSessionID(ctx context.Context, queries *db.Queries, sessionID string) (string, error) {
	rootID, err := queries.GetRootSessionID(ctx, sessionID)
	if db.IsNoRows(err) {
		return sessionID, nil
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(rootID) == "" {
		return sessionID, nil
	}
	return rootID, nil
}

func lookupParentWorkerName(ctx context.Context, queries *db.Queries, parentSessionID string) (string, error) {
	rec, err := queries.GetWorkerByChildSession(ctx, db.NullString(parentSessionID))
	if err == nil {
		return rec.Name, nil
	}
	if !db.IsNoRows(err) {
		return "", err
	}
	return "", nil
}

const MaxWorkerPrerequisites = 32

var ErrWorkerPrerequisitesPending = errors.New("worker prerequisites not ready")

func parseAfterWorkers(args map[string]any) ([]string, error) {
	raw, exists := args["after_workers"]
	if !exists {
		return nil, nil
	}
	var ids []string
	switch values := raw.(type) {
	case []any:
		for _, v := range values {
			s, ok := v.(string)
			if !ok {
				return nil, taskbrief.Invalid("after_workers", "expected_worker_names")
			}
			ids = append(ids, strings.TrimSpace(s))
		}
	case []string:
		ids = append(ids, values...)
	default:
		return nil, taskbrief.Invalid("after_workers", "expected_worker_names")
	}
	if len(ids) > MaxWorkerPrerequisites {
		return nil, taskbrief.Invalid("after_workers", "too_many_prerequisites")
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if id == "" || seen[id] {
			return nil, taskbrief.Invalid("after_workers", "empty_or_repeated_worker_name")
		}
		seen[id] = true
	}
	return ids, nil
}

func validatePrerequisites(ctx context.Context, task api.WorkerTask, get func(string) (*api.WorkerTask, bool)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(task.AfterWorkers) == 0 {
		return nil
	}
	if len(task.AfterWorkers) > MaxWorkerPrerequisites || task.ChildSessionID != "" || task.EffectiveScope().BaseOverlayID != "" {
		return taskbrief.Invalid("after_workers", "requires_fresh_primary_workspace")
	}
	seen := make(map[string]bool, len(task.AfterWorkers))
	for _, id := range task.AfterWorkers {
		upstream, ok := get(id)
		if !ok || upstream == nil || id == task.ID || seen[id] || upstream.ParentSessionID != task.ParentSessionID || upstream.ProjectID != task.ProjectID || upstream.WorkspaceRootID != task.WorkspaceRootID || upstream.PrimaryRootPath() != task.PrimaryRootPath() {
			return taskbrief.Invalid("after_workers", "requires_distinct_existing_sibling_jobs_in_same_root")
		}
		seen[id] = true
	}
	return nil
}
