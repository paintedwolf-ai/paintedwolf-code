package scope

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// DatabaseWorkers resolves the assignment from the durable queue. Missing or
// superseded child bindings must never fall back to a coordinator scope.
type DatabaseWorkers interface {
	GetLatestByChildSessionID(context.Context, string) (*api.WorkerTask, bool)
}

func (m *Service) BindDatabaseWorkers(workers DatabaseWorkers) {
	if m != nil {
		m.databaseViews.workers = workers
	}
}

type databaseAssignment struct {
	id      string
	attempt int
}

func (m *Service) databaseAssignment(ctx context.Context, sess *api.Session) (databaseAssignment, bool) {
	if !sess.IsWorkerChild() {
		return databaseAssignment{}, true
	}
	if m.databaseViews.workers == nil {
		return databaseAssignment{}, false
	}
	task, ok := m.databaseViews.workers.GetLatestByChildSessionID(ctx, sess.ID)
	if !ok || task == nil || task.ID == "" || task.Attempt < 1 || task.ProjectID != sess.ProjectID || task.ParentSessionID != sess.ParentSessionID || task.ChildSessionID != sess.ID ||
		(task.Status != api.WorkerStatusRunning && task.Status != api.WorkerStatusComplete) {
		return databaseAssignment{}, false
	}
	if job := workercontext.Job(ctx); job != "" && job != task.ID {
		return databaseAssignment{}, false
	}
	return databaseAssignment{task.ID, task.Attempt}, true
}

func (a databaseAssignment) bind(ctx context.Context, session, profile string) context.Context {
	return sandbox.WithActorScope(ctx, session, profile, a.id)
}

type databasePythonCheck func(context.Context, *api.Session, []projectroot.RootRef, string, *sandbox.Boundary) bool

func (m *Service) BindDatabasePython(available func() bool, ready databasePythonCheck) {
	m.databaseViews.python = func(ctx context.Context, sess *api.Session, refs []projectroot.RootRef, profile string, b *sandbox.Boundary) bool {
		return available() && ready(ctx, sess, refs, profile, b)
	}
}

func (m *Service) databaseRows(ctx context.Context, sess *api.Session, profile string, refs []projectroot.RootRef, rows []map[string]any, kick bool) {
	f, ctx := m.databaseFrame(ctx, sess, profile)
	if f == nil {
		return
	}
	discovery := prompts.DatabaseDiscoveryFor(sess.ProviderID, sess.Model)
	python := discovery == prompts.DatabaseWorked && m.databaseViews.python != nil && m.databaseViews.boundary.DatabasePythonAllowed(ctx, sess.ID, profile) && m.databaseViews.python(ctx, sess, refs, profile, m.databaseViews.boundary)
	byID := make(map[string]projectroot.RootRef, len(refs))
	for _, ref := range refs {
		byID[ref.ID] = ref
	}
	for _, row := range rows {
		id, _ := row["id"].(string)
		ref, ok := byID[id]
		if !ok || !prompts.DatabaseRootMatches(row, ref, kick) {
			continue
		}
		operand, basename, ro := f.Operand(ref.ID, ref.Label)
		if operand == "" {
			continue
		}
		row["database_root_generation"] = f.Epoch()
		row["database_candidate"] = prompts.DatabaseCandidate{Discovery: discovery, Profile: profile, Python: python, Basename: basename, Variable: ref.Variable, RootID: ref.ID, Label: ref.Label, Namespace: f.Namespace(), Operand: operand, Writable: !ro, RootGeneration: f.Epoch()}
	}
}

// RefreshDatabaseRows projects the live mapping at kick delivery, not enqueue.
func (m *Service) RefreshDatabaseRows(ctx context.Context, session, profile string, vars map[string]any) {
	rows, ok := vars["after"].([]map[string]any)
	if !ok {
		return
	}
	vars["after"] = m.projectDatabases(ctx, session, profile, rows, true)
}

// ProjectDatabases retains the immutable workspace rows. The recipient's
// database rights and storage are looked up afresh for each delivery.
func (m *Service) ProjectDatabases(ctx context.Context, session, profile string, rows []map[string]any) []map[string]any {
	return m.projectDatabases(ctx, session, profile, rows, false)
}

func (m *Service) projectDatabases(ctx context.Context, session, profile string, rows []map[string]any, kick bool) []map[string]any {
	next := make([]map[string]any, len(rows))
	for i, row := range rows {
		next[i] = maps.Clone(row)
		prompts.ClearDatabaseClaims(next[i])
	}
	if m == nil || profile == "" || len(next) == 0 || m.databases == nil || m.store == nil {
		return next
	}
	sess, err := m.store.Get(ctx, session)
	if err != nil || sess == nil {
		return next
	}
	refs, err := m.Roots(ctx, sess)
	if err != nil {
		return next
	}
	m.databaseRows(ctx, sess, profile, refs, next, kick)
	return next
}
