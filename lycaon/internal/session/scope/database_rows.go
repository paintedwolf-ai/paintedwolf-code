package scope

import (
	"context"
	"maps"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// DatabaseWorkers resolves the assignment from the durable queue. Missing or
// superseded child bindings must never fall back to a coordinator scope.
type DatabaseWorkers interface {
	// The last argument names a settled job to review; empty selects the
	// child's current job.
	DatabaseAssignment(ctx context.Context, project, parent, child, settled string) (string, int64, api.WorkerStatus, bool)
}

func (m *Service) BindDatabaseWorkers(workers DatabaseWorkers) {
	if m != nil {
		m.databaseViews.workers = workers
	}
}

type databaseAssignment struct {
	id      string
	attempt int64
	status  api.WorkerStatus
	owner   string
	mode    api.SessionMode
}

// settledJob names the finished round this view reviews, if it is one.
func (a databaseAssignment) settledJob() string {
	if a.status == api.WorkerStatusComplete {
		return a.id
	}
	return ""
}

// rootAuthority resolves the chat that owns the session's database folder.
func (m *Service) rootAuthority(ctx context.Context, sessionID string) (store.RootAuthority, bool) {
	resolver, ok := m.store.(interface {
		ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error)
	})
	if !ok {
		return store.RootAuthority{}, false
	}
	root, err := resolver.ResolveEffectiveMode(ctx, sessionID)
	return root, err == nil && root.RootSessionID != ""
}

func (m *Service) databaseAssignment(ctx context.Context, sess *api.Session, settled string) (databaseAssignment, bool) {
	root, ok := m.rootAuthority(ctx, sess.ID)
	if !ok {
		return databaseAssignment{}, false
	}
	mode, err := root.WithModeIntent(nil)
	if err != nil || sess.Mode != mode || (sess.RootSessionID != "" && sess.RootSessionID != root.RootSessionID) {
		return databaseAssignment{}, false
	}
	assignment := databaseAssignment{owner: root.RootSessionID, mode: mode}
	if !sess.IsWorkerChild() {
		return assignment, root.RootSessionID == sess.ID
	}
	if m.databaseViews.workers == nil {
		return databaseAssignment{}, false
	}
	id, attempt, status, ok := m.databaseViews.workers.DatabaseAssignment(ctx, sess.ProjectID, sess.ParentSessionID, sess.ID, settled)
	if !ok {
		return databaseAssignment{}, false
	}
	if job := workercontext.Job(ctx); job != "" && job != id {
		return databaseAssignment{}, false
	}
	parent, err := m.store.Get(ctx, root.RootSessionID)
	if err != nil || parent == nil || parent.IsWorkerChild() || parent.Mode != mode || parent.ProjectID != sess.ProjectID || parent.OwnerPersonID != sess.OwnerPersonID {
		return databaseAssignment{}, false
	}
	assignment.id, assignment.attempt, assignment.status = id, attempt, status
	return assignment, true
}

func (a databaseAssignment) bind(ctx context.Context, session, profile string) context.Context {
	return sandbox.WithActorScope(ctx, session, profile, a.id)
}

func (m *Service) databaseRows(ctx context.Context, sess *api.Session, profile string, refs []projectroot.RootRef, rows []map[string]any, kick bool) {
	byID := make(map[string]projectroot.RootRef, len(refs))
	for _, ref := range refs {
		byID[ref.ID] = ref
	}
	// Folder keys belong to the guest environment even without a SQL grant.
	if m.databaseViews.boundary.PythonFolderAllowed(ctx, sess.ID, profile) {
		for _, row := range rows {
			id, _ := row["id"].(string)
			if ref, ok := byID[id]; ok && ref.PythonVariable() != "" {
				if binding := prompts.BindFolder(ref, profile); binding.Matches(row, profile, !kick) {
					row["python_folder_candidate"] = binding
				}
			}
		}
	}
	if m.databases == nil {
		return
	}
	f := m.databaseFrame(ctx, sess, profile, nil)
	if f == nil {
		return
	}
	for _, row := range rows {
		id, _ := row["id"].(string)
		ref, ok := byID[id]
		binding := prompts.BindFolder(ref, profile)
		if !ok || !binding.Matches(row, profile, !kick) {
			continue
		}
		operand, _, ro := f.Operand(ref.ID, ref.Label)
		if operand == "" {
			continue
		}
		row["database_root_generation"] = f.Epoch()
		row["database_candidate"] = prompts.DatabaseCandidate{FolderBinding: binding, Operand: operand, Writable: !ro, RootGeneration: f.Epoch()}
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
	if m == nil || profile == "" || len(next) == 0 || m.store == nil {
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
