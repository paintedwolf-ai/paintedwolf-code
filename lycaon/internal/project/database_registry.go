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
// projection. The next capture or guard must resolve that authority anew.
type DatabaseRootView func(Root) (authority string, visible, readonly bool)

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

// WithInventory shares the registry's actual attachment mutation lock. No
// admitted callback may wait for a user, open the graph, or write to a pipe.
func (d *databaseRegistry) WithInventory(ctx context.Context, fn func(workspace.Inventory) error) error {
	if d.registry == nil || d.view == nil {
		return workspace.ErrUnavailable
	}
	r := d.registry
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	p, err := d.project(ctx)
	if err != nil {
		return err
	}
	return d.withProject(ctx, p, fn)
}

// WithPeer keeps attachment changes serialized across both actor projections.
// Never nest independent WithInventory calls on the same mutation lock.
func (d *databaseRegistry) WithPeer(ctx context.Context, other workspace.Registry, fn func(workspace.Inventory, workspace.Inventory) error) error {
	peer, ok := other.(*databaseRegistry)
	if !ok || peer.registry != d.registry || peer.scope.Project != d.scope.Project || peer.scope.Session != d.scope.Session || peer.view == nil {
		return workspace.ErrUnavailable
	}
	r := d.registry
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	p, err := d.project(ctx)
	if err != nil {
		return err
	}
	return d.withProject(ctx, p, func(a workspace.Inventory) error {
		return peer.withProject(ctx, p, func(b workspace.Inventory) error { return fn(a, b) })
	})
}
func (d *databaseRegistry) withProject(ctx context.Context, p *Project, fn func(workspace.Inventory) error) error {
	r := d.registry
	inv := workspace.Inventory{Retired: r.retiredVariablesLocked(d.scope.Project), Scope: d.scope, Generation: int64(p.RootsGeneration)}
	state := r.databases.history[d.scope.Session]
	if state.Blocked || state.Project != "" && state.Project != p.ID {
		return workspace.Unreadable(errNameHistory)
	}
	inv.Namespace = r.databases.namespaces[p.ID][d.scope.Session]
	inv.Changes = state.Changes
	view, err := d.view(ctx, p)
	if err != nil {
		return workspace.Unreadable(err)
	}
	if view == nil {
		return workspace.ErrUnavailable
	}
	for _, root := range p.Roots {
		auth, visible, ro := view(root)
		if auth == "" {
			return workspace.ErrUnavailable
		}
		inv.Roots = append(inv.Roots, workspace.Root{
			ID: root.ID, Label: root.Label, Variable: root.Variable,
			Authority: fmt.Sprintf("%d/%q/%q", r.databases.epochs[root.ID], root.Path, auth),
			Visible:   visible, ReadOnly: ro, Frozen: p.Promotion != nil && p.Promotion.Phase != PromotionCommitted,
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
	return fn(inv)
}

// assignmentReservedLocked lists the variables a new or renamed folder may not take.
func (r *SQLRegistry) assignmentReservedLocked(id string) map[string]struct{} {
	return r.databases.reserved(id, r.retiredVariablesLocked(id))
}

// RestoreDatabaseSessions reserves every chat's database name before the first
// change after a restart.
func (r *SQLRegistry) RestoreDatabaseSessions(ctx context.Context) error {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	return r.databases.restoreSessions(ctx, r.db, func(id string) (workspace.Inventory, error) {
		p, err := r.Get(ctx, id)
		if err != nil {
			return workspace.Inventory{}, err
		}
		inv := workspace.Inventory{Retired: r.retiredVariablesLocked(p.ID)}
		for _, root := range p.Roots {
			inv.Roots = append(inv.Roots, workspace.Root{ID: root.ID, Label: root.Label, Variable: root.Variable})
		}
		return inv, nil
	})
}

func (r *SQLRegistry) RestoreDatabaseNamespace(id, session, name string) {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	r.databases.restore(id, session, name)
}

func (r *SQLRegistry) ReleaseDatabaseNamespace(ctx context.Context, session string) error {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	return r.databases.release(ctx, r.db, session)
}
