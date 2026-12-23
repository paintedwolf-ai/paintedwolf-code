package project

import (
	"context"
	"database/sql"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// DatabaseView projects the caller's current worktree and permissions. Only
// already admitted roots may be visible. Changes must advance authority.
type DatabaseView func(context.Context, *Project) (DatabaseRootView, error)

// DatabaseRootView may retain actor authority only for one inventory
// projection. The next capture or guard must resolve that authority anew.
type DatabaseRootView func(Root) (authority string, visible, readonly bool)

type databaseRegistry struct {
	registry *SQLRegistry
	scope    workspace.Scope
	view     DatabaseView
}

func (r *SQLRegistry) DatabaseRegistry(scope workspace.Scope, view DatabaseView) workspace.Registry {
	return &databaseRegistry{registry: r, scope: scope, view: view}
}

// authorityPrefix keys each root's authority epoch. It is saved with the
// change that advances it: an epoch that restarted at zero would match
// approvals given for an earlier name.
const authorityPrefix = "workspace-authority/v1/"

// advanceDatabaseEpoch saves the next epoch in the caller's transaction and
// returns the step that publishes it after the commit.
func (r *SQLRegistry) advanceDatabaseEpoch(ctx context.Context, tx *sql.Tx, rootID string) (func(), error) {
	var epoch uint64
	if err := tx.QueryRowContext(ctx, `INSERT INTO store_meta(key,value) VALUES(?,'1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(value AS INTEGER)+1 AS TEXT) RETURNING CAST(value AS INTEGER)`, authorityPrefix+rootID).Scan(&epoch); err != nil {
		return nil, err
	}
	return func() {
		if r.databaseEpochs == nil {
			r.databaseEpochs = make(map[string]uint64)
		}
		r.databaseEpochs[rootID] = epoch
	}, nil
}

func (r *SQLRegistry) restoreDatabaseEpochsLocked(ctx context.Context) error {
	rows, err := r.db.QueryContext(ctx, `SELECT substr(key,length(?1)+1),CAST(value AS INTEGER) FROM store_meta WHERE key GLOB ?1||'*'`, authorityPrefix)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	epochs := map[string]uint64{}
	for rows.Next() {
		var root string
		var epoch uint64
		if err := rows.Scan(&root, &epoch); err != nil {
			return err
		}
		epochs[root] = epoch
	}
	r.databaseEpochs = epochs
	return rows.Err()
}

func afterLabel(p *Project, id string) string {
	root, _ := rootByID(p.Roots, id)
	return root.Label
}

func (r *SQLRegistry) databaseLabelsLocked(id string) []string {
	var labels []string
	for _, ns := range r.databaseNamespaces[id] {
		labels = append(labels, ns)
	}
	return labels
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
	p, err := r.Get(ctx, d.scope.Project)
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
	p, err := r.Get(ctx, d.scope.Project)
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
	state := r.databaseHistory[d.scope.Session]
	if state.Blocked || state.Project != "" && state.Project != p.ID {
		return workspace.ErrUnavailable
	}
	inv.Namespace = r.databaseNamespaces[p.ID][d.scope.Session]
	inv.Changes = state.Changes
	view, err := d.view(ctx, p)
	if err != nil {
		return err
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
			Authority: workspace.RootAuthority{Epoch: r.databaseEpochs[root.ID], Path: root.Path, Actor: auth}.String(),
			Visible:   visible, ReadOnly: ro, Frozen: p.Promotion != nil && p.Promotion.Phase != PromotionCommitted,
		})
	}
	inv.Reserve = func(name string) error {
		for _, root := range p.Roots {
			if strings.EqualFold(name, root.Label) || strings.EqualFold(name, root.Variable) {
				return ErrReservedRootLabel
			}
		}
		r.reserveDatabaseLocked(p.ID, d.scope.Session, name)
		return nil
	}
	return fn(inv)
}

func (r *SQLRegistry) assignmentReservedLocked(id string) map[string]struct{} {
	out := r.retiredVariablesLocked(id)
	for _, name := range r.databaseNamespaces[id] {
		if out == nil {
			out = make(map[string]struct{})
		}
		out[name] = struct{}{}
	}
	return out
}

func (r *SQLRegistry) reserveDatabaseLocked(id, session, name string) {
	if r.databaseNamespaces == nil {
		r.databaseNamespaces = make(map[string]map[string]string)
	}
	if r.databaseNamespaces[id] == nil {
		r.databaseNamespaces[id] = make(map[string]string)
	}
	r.databaseNamespaces[id][session] = name
}

func (r *SQLRegistry) RestoreDatabaseNamespace(id, session, name string) {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	if state := r.databaseHistory[session]; state.Namespace != "" && state.Namespace != name {
		state.Blocked = true
		r.databaseHistory[session] = state
		return
	}
	r.reserveDatabaseLocked(id, session, name)
}

func (r *SQLRegistry) ReleaseDatabaseNamespace(ctx context.Context, session string) error {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	if _, ok := r.databaseHistory[session]; ok {
		key := historyPrefix + session
		if _, err := r.db.ExecContext(ctx, `DELETE FROM store_meta WHERE key=? OR (key>=? AND key<?)`, key, key+"/", key+"0"); err != nil {
			return err
		}
		delete(r.databaseHistory, session)

	}
	for id, names := range r.databaseNamespaces {
		delete(names, session)
		if len(names) == 0 {
			delete(r.databaseNamespaces, id)
		}
	}
	return nil
}
