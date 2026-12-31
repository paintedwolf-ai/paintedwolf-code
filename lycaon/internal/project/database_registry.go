package project

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// DatabaseView projects the caller's current worktree and permissions. Only
// already admitted roots may be visible. Changes must advance authority.
type DatabaseView func(context.Context, *Project) (DatabaseRootView, error)

// DatabaseRootView may retain actor authority only for one inventory
// projection. The next capture or guard must resolve that authority anew. An
// error says that the folder could not be checked, which is not an answer.
type DatabaseRootView func(Root) (authority string, visible, readonly bool, err error)

// errNameHistory reports a session whose saved database names cannot be
// restored. Its databases still exist.
var errNameHistory = errors.New("session database names are blocked")

type databaseRegistry struct {
	registry *SQLRegistry
	scope    workspace.Scope
	view     DatabaseView
}

func (r *SQLRegistry) DatabaseRegistry(scope workspace.Scope, view DatabaseView) workspace.Registry {
	return &databaseRegistry{registry: r, scope: scope, view: view}
}

func afterLabel(p *Project, id string) string {
	root, _ := rootByID(p.Roots, id)
	return root.Label
}

// project reads the caller's project. Only its absence is an answer.
func (d *databaseRegistry) project(ctx context.Context) (*Project, error) {
	p, err := d.registry.Get(ctx, d.scope.Project)
	if errors.Is(err, ErrNotFound) {
		return nil, workspace.ErrUnavailable
	}
	return p, workspace.Unreadable(err)
}

// observedRoot is what the caller may see of one folder.
type observedRoot struct {
	authority         string
	visible, readonly bool
	unread            string
}

// WithInventory holds the project's folder lock through fn, so no folder change
// overlaps it. fn must not wait for a user, open the graph, or write to a pipe.
func (d *databaseRegistry) WithInventory(ctx context.Context, fn func(workspace.Inventory) error) error {
	r := d.registry
	if r == nil || d.view == nil {
		return workspace.ErrUnavailable
	}
	// Observe before locking. Deliver only if no change overtook the read.
	lock := r.folders.project(d.scope.Project)
	for {
		changes := lock.changes.Load()
		p, err := d.project(ctx)
		if err != nil {
			return err
		}
		observed, err := d.observe(ctx, p)
		if err != nil {
			return err
		}
		current, err := func() (bool, error) {
			lock.Lock()
			defer lock.Unlock()
			if lock.changes.Load() != changes {
				return false, nil
			}
			inv, err := d.inventory(p, observed)
			if err != nil {
				return true, err
			}
			return true, fn(inv)
		}()
		if current {
			return err
		}
	}
}

func (d *databaseRegistry) observe(ctx context.Context, p *Project) ([]observedRoot, error) {
	view, err := d.view(ctx, p)
	if err != nil {
		return nil, workspace.Unreadable(err)
	}
	if view == nil {
		return nil, workspace.ErrUnavailable
	}
	out := make([]observedRoot, len(p.Roots))
	for i, root := range p.Roots {
		var unread error
		if out[i].authority, out[i].visible, out[i].readonly, unread = view(root); unread != nil {
			out[i].visible, out[i].unread = true, unread.Error()
		}
		if out[i].authority == "" {
			return nil, workspace.ErrUnavailable
		}
	}
	return out, nil
}

// inventory joins an observation with the names this process holds. The caller
// holds the project's folder lock.
func (d *databaseRegistry) inventory(p *Project, observed []observedRoot) (workspace.Inventory, error) {
	r := d.registry
	r.nameChats(p)
	names := r.databases.session(p.ID, d.scope.Session)
	if names.blocked {
		return workspace.Inventory{}, workspace.Unreadable(errNameHistory)
	}
	inv := workspace.Inventory{
		Retired: r.retired.forProject(p.ID), Scope: d.scope, Generation: int64(p.RootsGeneration),
		Namespace: names.namespace, Changes: names.changes,
	}
	for i, root := range p.Roots {
		inv.Roots = append(inv.Roots, workspace.Root{
			ID: root.ID, Label: root.Label, Variable: root.Variable,
			Authority: fmt.Sprintf("%d/%q/%q", r.databases.epoch(root.ID), root.Path, observed[i].authority),
			Visible:   observed[i].visible, ReadOnly: observed[i].readonly, Unread: observed[i].unread, Frozen: p.Promotion != nil && p.Promotion.Phase != PromotionCommitted,
		})
	}
	inv.Reserve = func(name string) error {
		for _, root := range p.Roots {
			if strings.EqualFold(name, root.Label) || strings.EqualFold(name, root.Variable) {
				return ErrReservedRootLabel
			}
		}
		r.databases.reserve(p.ID, d.scope.Session, name)
		return nil
	}
	return inv, nil
}

// assignmentReserved lists the variables a new or renamed folder may not take.
// The caller holds the project's folder lock.
func (r *SQLRegistry) assignmentReserved(id string) map[string]struct{} {
	return r.databases.reserved(id, r.retired.forProject(id))
}

// RestoreDatabaseSessions reloads the names chats use for their databases.
func (r *SQLRegistry) RestoreDatabaseSessions(ctx context.Context) error {
	return r.databases.restoreSessions(ctx, r.db)
}

// DatabaseProject returns the project of a chat that RestoreDatabaseSessions
// read.
func (r *SQLRegistry) DatabaseProject(session string) (string, bool) {
	return r.databases.project(session)
}

// nameChats names the restored chats that have no database name yet. A chat's
// name may not repeat a folder's, and p is the last reading before any folder
// changes, so no change can take a name a chat already uses. The caller holds
// the project's folder lock.
func (r *SQLRegistry) nameChats(p *Project) {
	inv := workspace.Inventory{Retired: r.retired.forProject(p.ID)}
	for _, root := range p.Roots {
		inv.Roots = append(inv.Roots, workspace.Root{ID: root.ID, Label: root.Label, Variable: root.Variable})
	}
	r.databases.nameChats(p.ID, inv.AvailableNamespace())
}

func (r *SQLRegistry) RestoreDatabaseNamespace(id, session, name string) {
	defer r.folders.acquire(id).Unlock()
	r.databases.restore(id, session, name)
}

func (r *SQLRegistry) ReleaseDatabaseNamespace(ctx context.Context, session string) error {
	defer r.folders.acquireAll(r.databases.projects(session))()
	return r.databases.release(ctx, r.db, session)
}
