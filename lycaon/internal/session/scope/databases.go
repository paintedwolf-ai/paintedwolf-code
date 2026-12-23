package scope

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) BindDatabases(ctx context.Context, folders *scratch.Folders, boundary *sandbox.Boundary) error {
	r, ok := m.projects.(*project.SQLRegistry)
	if !ok || r == nil || m.store == nil {
		return nil
	}
	if err := r.RestoreDatabaseSessions(ctx); err != nil {
		return err
	}
	err := folders.BindDatabases(ctx, func(id, name, dir string) error {
		sess, err := m.store.Get(ctx, id)
		if err != nil {
			return err
		}
		if sess == nil || sess.ProjectID == "" {
			return nil
		}
		ns, err := workspace.RestoreDirectory(ctx, dir, sess.ProjectID, name)
		if err != nil {
			// Isolate damage to this session. Other chats must still open.
			m.databaseViews.blocked.Store(name, true)
		} else if ns != "" {
			r.RestoreDatabaseNamespace(sess.ProjectID, name, ns)
		}
		return nil
	}, func(name string) (func(bool) error, error) {
		return m.databaseViews.clear(context.WithoutCancel(ctx), name, r)
	})
	if err == nil {
		m.databases = folders
		m.databaseViews.boundary = boundary
	}
	return err
}

// DatabaseFrame shares the root session's spelling ledger. Workers have separate
// saved investigations. A changed session or worktree cannot reuse a lease.
func (m *Service) DatabaseFrame(ctx context.Context, sess *api.Session, profile string) *workspace.Frame {
	f, _ := m.OpenDatabaseFrame(ctx, sess, profile)
	return f
}

// OpenDatabaseFrame is DatabaseFrame for a caller that reports why a session
// has none. A nil frame without an error means this caller has no databases.
// An error means the host could not read an authorized caller's databases.
func (m *Service) OpenDatabaseFrame(ctx context.Context, sess *api.Session, profile string) (*workspace.Frame, error) {
	return m.databaseFrame(ctx, sess, profile, nil)
}

// InvestigationFrame permits a reviewed transfer on exactly the selected
// attempt. The ordinary execution and prompt paths exclude settled jobs.
func (m *Service) InvestigationFrame(ctx context.Context, sess *api.Session, profile string, task *api.WorkerTask) (*workspace.Frame, error) {
	return m.databaseFrame(ctx, sess, profile, task)
}

var errDatabasesClosed = errors.New("session databases are closed or need recovery")

// withoutDatabases keeps an authority answer apart from a failure to read it.
func withoutDatabases(err error) error {
	if errors.Is(err, workspace.ErrUnavailable) || errors.Is(err, workspace.ErrStale) {
		return nil
	}
	return err
}

// Project prompt capabilities through the same actor used to capture the
// frame. The caller may be a parent session or an earlier queued kick.
func (m *Service) databaseFrame(ctx context.Context, sess *api.Session, profile string, task *api.WorkerTask) (*workspace.Frame, error) {
	if m == nil || m.databases == nil || sess == nil || sess.ID == "" || sess.ProjectID == "" {
		return nil, nil
	}
	actor := sess.ID
	if profile == "" {
		profile = toolprofiles.DefaultToolProfileID
	}
	assignment, err := m.databaseAssignment(ctx, sess)
	if err != nil {
		return nil, withoutDatabases(err)
	}
	if task != nil {
		if task.ID == "" || task.ID != assignment.id || int64(task.Attempt) != assignment.attempt || task.Status != assignment.status || assignment.mode == api.SessionModeAsk {
			return nil, nil
		}
	} else if assignment.status == api.WorkerStatusComplete {
		return nil, nil
	}
	ctx = assignment.bind(ctx, actor, profile)
	return m.captureDatabaseFrame(ctx, sess, profile, assignment)
}

func (m *Service) captureDatabaseFrame(ctx context.Context, sess *api.Session, profile string, assignment databaseAssignment) (*workspace.Frame, error) {
	r, ok := m.projects.(*project.SQLRegistry)
	if !ok || r == nil {
		return nil, nil
	}
	actor, owner := sess.ID, assignment.owner
	policy, visible, writable := m.databaseViews.boundary.DatabaseAuthority(ctx, actor, profile)
	if !visible {
		return nil, nil
	}
	person, agent, parent := sess.OwnerPersonID, sess.AgentType, sess.ParentSessionID
	name, err := m.databases.SessionName(ctx, owner)
	if err != nil {
		return nil, err
	}
	dir, err := m.databases.DatabasePath(name)
	if err != nil {
		return nil, err
	}
	b, bound, err := m.bindingFor(ctx, owner)
	if err != nil {
		return nil, err
	}
	// Validate the Git binding before entering the short registry guard.
	// Never run Git while holding an attachment or publication lock.
	var checkout map[string]string
	if bound {
		refs, err := m.Roots(ctx, sess)
		if err != nil {
			return nil, err
		}
		checkout = make(map[string]string, len(refs))
		for _, ref := range refs {
			checkout[ref.ID] = ref.Path
		}
	}
	scope := workspace.Scope{Project: sess.ProjectID, Session: name, Principal: actor, Actor: fmt.Sprintf("%q/%q/%q/%q/%q", owner, actor, b.ID, person, policy)}
	if assignment.id != "" {
		scope.Actor += fmt.Sprintf("/%q/%d", assignment.id, assignment.attempt)
	}
	// Registry callbacks serialize access. A captured frame may lose a
	// physical checkout but never regain it or follow a different directory.
	roots := make(map[string]os.FileInfo)
	authorized := false
	reg := r.DatabaseRegistry(scope, func(ctx context.Context, p *project.Project) (project.DatabaseRootView, error) {
		current, err := m.store.Get(ctx, actor)
		if err != nil {
			return nil, err
		}
		if current == nil || current.ProjectID != p.ID {
			return nil, workspace.ErrUnavailable
		}
		active, err := m.databaseAssignment(ctx, current)
		if err != nil {
			return nil, err
		}
		if active != assignment || current.ParentSessionID != parent {
			return nil, workspace.ErrStale
		}
		if caller := sandbox.ScopeTokensFromContext(ctx); sandbox.SessionIDFromContext(ctx) == actor && caller != (sandbox.ScopeTokens{}) && (caller.Self != profile || caller.Job != active.id) {
			return nil, workspace.ErrStale
		}
		ctx = active.bind(ctx, actor, profile)
		now, ok, err := m.bindingFor(ctx, owner)
		if err != nil {
			return nil, err
		}
		if ok != bound || now != b {
			return nil, workspace.ErrStale
		}
		live, allowed, permit := m.databaseViews.boundary.DatabaseAuthority(ctx, actor, profile)
		if !allowed || permit != writable || live != policy || current.OwnerPersonID != person || current.AgentType != agent {
			return nil, workspace.ErrStale
		}
		authorized = true
		return func(root project.Root) (string, bool, bool) {
			path := root.Path
			if bound {
				path = checkout[root.ID]
			}
			var info os.FileInfo
			if path != "" && root.Kind != project.RootKindOutside && !confine.PathObservationRestricted(root.Path) && !confine.PathObservationRestricted(path) {
				if found, err := os.Lstat(path); err == nil && found.IsDir() {
					info = found
				}
			}
			if prior, seen := roots[root.ID]; seen && (prior == nil || info == nil || !os.SameFile(prior, info)) {
				info = nil
			}
			roots[root.ID] = info
			visible := info != nil
			return fmt.Sprintf("%q/%q/%q/%q", now.ID, path, active.mode, current.Posture), visible, !writable || active.mode == api.SessionModeAsk || active.status == api.WorkerStatusComplete
		}, nil
	})
	d := m.databaseViews.get(owner, name, dir, m.databases)
	if d == nil {
		return nil, errDatabasesClosed
	}
	f, err := d.Capture(ctx, reg, scope)
	if err != nil && !authorized {
		return nil, withoutDatabases(err)
	}
	return f, err
}

type databaseViews struct {
	workers  DatabaseWorkers
	boundary *sandbox.Boundary
	mu       sync.Mutex
	views    map[string]databaseView
	closed   bool
	blocked  sync.Map
}

type databaseView struct {
	owner     string
	directory *workspace.Directory
	retiring  bool
}

// CloseDatabases ends host ownership, never the durable namespace. A concurrent
// caller sees closed before a directory can disappear from the registry.
func (m *Service) CloseDatabases() error {
	if m == nil {
		return nil
	}
	v := &m.databaseViews
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	var errs []error
	for name, entry := range v.views {
		if err := v.retire(name, entry); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (v *databaseViews) retire(name string, entry databaseView) error {
	// Do not discard the old namespace until final SQL pool release was
	// confirmed. Reaping a tombstone must also check delayed driver failures.
	entry.retiring = true
	v.views[name] = entry
	if err := entry.directory.Retire(); err != nil {
		return err
	}
	if err := entry.directory.Close(); err != nil {
		return err
	}
	delete(v.views, name)
	return nil
}

// DisposeDatabases follows root chat disposal. A worker shares this directory
// with its parent. Never release another chat's leases or erase reservations.
func (m *Service) DisposeDatabases(_ context.Context, session string) error {
	v := &m.databaseViews
	v.mu.Lock()
	defer v.mu.Unlock()
	for name, entry := range v.views {
		if entry.owner != session {
			continue
		}
		if err := v.retire(name, entry); err != nil && !errors.Is(err, workspace.ErrBusy) {
			return err
		}
	}
	return nil
}

func (v *databaseViews) get(owner, name, dir string, folders *scratch.Folders) *workspace.Directory {
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, blocked := v.blocked.Load(name); v.closed || blocked {
		return nil
	}
	if v.views == nil {
		v.views = map[string]databaseView{}
	}
	if entry, ok := v.views[name]; ok {
		if entry.owner != owner {
			return nil
		}
		if !entry.retiring {
			return entry.directory
		}
		if entry.directory.Close() != nil {
			return nil
		}
		delete(v.views, name)
	}
	d := workspace.NewDirectory(dir, func() error { return folders.CreateDatabase(name) })
	v.views[name] = databaseView{owner: owner, directory: d}
	return d
}
func (v *databaseViews) clear(ctx context.Context, name string, r *project.SQLRegistry) (func(bool) error, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return nil, workspace.ErrUnavailable
	}
	if d := v.views[name].directory; d != nil {
		if err := d.Close(); err != nil {
			return nil, err
		}
		delete(v.views, name)
	}
	v.blocked.Store(name, true)
	return func(success bool) error {
		if success {
			if err := r.ReleaseDatabaseNamespace(ctx, name); err != nil {
				return err
			}
			v.blocked.Delete(name)
		}
		return nil
	}, nil
}

// DatabaseReviewBoundary is the exact sandbox that issued the session view.
func (m *Service) DatabaseReviewBoundary() *sandbox.Boundary { return m.databaseViews.boundary }
