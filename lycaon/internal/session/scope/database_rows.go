package scope

import (
	"context"
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/pkg/api"
)

// DatabaseWorkers resolves the assignment from the durable queue. Missing or
// superseded child bindings must never fall back to a coordinator scope. They
// are workspace.ErrStale; any other error is a failure to read the queue.
type DatabaseWorkers interface {
	// The last argument names a settled job to review; empty selects the
	// child's current job.
	DatabaseAssignment(ctx context.Context, project, parent, child, settled string) (string, int64, api.WorkerStatus, error)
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

type rootResolver interface {
	ResolveEffectiveMode(context.Context, string) (store.RootAuthority, error)
}

// databaseOwner names the root chat, whose databases its workers share.
func (m *Service) databaseOwner(ctx context.Context, session string) (string, error) {
	resolver, ok := m.store.(rootResolver)
	if !ok {
		return "", workspace.ErrUnavailable
	}
	root, err := resolver.ResolveEffectiveMode(ctx, session)
	return root.RootSessionID, err
}

// settledJob names the finished round this view reviews, if it is one.
func (a databaseAssignment) settledJob() string {
	if a.status == api.WorkerStatusComplete {
		return a.id
	}
	return ""
}

func (m *Service) databaseAssignment(ctx context.Context, sess *api.Session, settled string) (databaseAssignment, error) {
	resolver, ok := m.store.(rootResolver)
	if !ok {
		return databaseAssignment{}, workspace.ErrUnavailable
	}
	root, err := resolver.ResolveEffectiveMode(ctx, sess.ID)
	if err != nil {
		return databaseAssignment{}, err
	}
	mode, err := root.WithModeIntent(nil)
	if err != nil {
		return databaseAssignment{}, err
	}
	if sess.Mode != mode || (sess.RootSessionID != "" && sess.RootSessionID != root.RootSessionID) {
		return databaseAssignment{}, workspace.ErrStale
	}
	assignment := databaseAssignment{owner: root.RootSessionID, mode: mode}
	if !sess.IsWorkerChild() {
		if root.RootSessionID != sess.ID {
			return databaseAssignment{}, workspace.ErrStale
		}
		return assignment, nil
	}
	if m.databaseViews.workers == nil {
		return databaseAssignment{}, workspace.ErrUnavailable
	}
	id, attempt, status, err := m.databaseViews.workers.DatabaseAssignment(ctx, sess.ProjectID, sess.ParentSessionID, sess.ID, settled)
	if err != nil {
		return databaseAssignment{}, err
	}
	if job := workercontext.Job(ctx); job != "" && job != id {
		return databaseAssignment{}, workspace.ErrStale
	}
	parent, err := m.store.Get(ctx, root.RootSessionID)
	if err != nil {
		return databaseAssignment{}, err
	}
	if parent == nil || parent.IsWorkerChild() || parent.Mode != mode || parent.ProjectID != sess.ProjectID || parent.OwnerPersonID != sess.OwnerPersonID {
		return databaseAssignment{}, workspace.ErrStale
	}
	assignment.id, assignment.attempt, assignment.status = id, attempt, status
	return assignment, nil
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
	f, err := m.databaseFrame(ctx, sess, profile, nil)
	if err != nil {
		// Only these two answer that this reader has no databases now.
		if !errors.Is(err, workspace.ErrUnavailable) && !errors.Is(err, workspace.ErrStale) {
			prompts.MarkDatabasesUnread(rows)
		}
		return
	}
	unread := map[string]bool{}
	for _, entry := range f.Entries() {
		unread[entry.RootID()] = entry.Unread()
	}
	for _, row := range rows {
		id, _ := row["id"].(string)
		if unread[id] {
			prompts.MarkFolderUnchecked(row)
			continue
		}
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
		row["database_candidate"] = prompts.DatabaseCandidate{FolderBinding: binding, Operand: operand, Records: workspace.QuotedOperand(f.Namespace(), workspace.RecordsName), Writable: !ro, RootGeneration: f.Epoch()}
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
	if errors.Is(err, store.ErrSessionNotFound) {
		// A chat that is not saved yet has no databases.
		return next
	}
	if err != nil {
		prompts.MarkDatabasesUnread(next)
		return next
	}
	refs, err := m.Roots(ctx, sess)
	if err != nil {
		prompts.MarkDatabasesUnread(next)
		return next
	}
	m.databaseRows(ctx, sess, profile, refs, next, kick)
	return next
}
