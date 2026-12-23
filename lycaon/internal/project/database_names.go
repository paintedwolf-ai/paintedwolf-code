package project

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// databaseNames keeps the names chats use for their databases, and the folder
// names a chat has already seen, so neither is given a second meaning. The
// project's folder lock orders its changes; mu only guards the maps, and is
// never held while waiting for the store.
type databaseNames struct {
	mu         sync.Mutex
	history    map[string]databaseHistory   // by session
	namespaces map[string]map[string]string // by project, then session
	epochs     map[string]uint64            // by root
}

// advanceEpoch ends every authority issued for a root before its name or path
// changed.
func (d *databaseNames) advanceEpoch(rootID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.epochs == nil {
		d.epochs = make(map[string]uint64)
	}
	d.epochs[rootID]++
}

func (d *databaseNames) epoch(rootID string) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.epochs[rootID]
}

type sessionNames struct {
	namespace string
	changes   []workspace.NameChange
	blocked   bool // unreadable history, or history that belongs to another project
}

func (d *databaseNames) session(project, session string) sessionNames {
	d.mu.Lock()
	defer d.mu.Unlock()
	state := d.history[session]
	return sessionNames{
		namespace: d.namespaces[project][session],
		changes:   state.Changes,
		blocked:   state.Blocked || state.Project != "" && state.Project != project,
	}
}

// projects lists the projects that hold a name for session, in a fixed order.
func (d *databaseNames) projects(session string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var ids []string
	if state := d.history[session]; state.Project != "" {
		ids = append(ids, state.Project)
	}
	for project, names := range d.namespaces {
		if _, ok := names[session]; ok {
			ids = append(ids, project)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (d *databaseNames) labels(project string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var labels []string
	for _, name := range d.namespaces[project] {
		labels = append(labels, name)
	}
	return labels
}

// reserved adds the project's database names to its retired variables.
func (d *databaseNames) reserved(project string, retired map[string]struct{}) map[string]struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, name := range d.namespaces[project] {
		if retired == nil {
			retired = make(map[string]struct{})
		}
		retired[name] = struct{}{}
	}
	return retired
}

func (d *databaseNames) reserve(project, session, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.reserveLocked(project, session, name)
}

func (d *databaseNames) reserveLocked(project, session, name string) {
	if d.namespaces == nil {
		d.namespaces = make(map[string]map[string]string)
	}
	if d.namespaces[project] == nil {
		d.namespaces[project] = make(map[string]string)
	}
	d.namespaces[project][session] = name
}

// restore reserves a stored name, or blocks the session when its recorded
// history names another one.
func (d *databaseNames) restore(project, session, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if state := d.history[session]; state.Namespace != "" && state.Namespace != name {
		state.Blocked = true
		d.history[session] = state
		return
	}
	d.reserveLocked(project, session, name)
}

// restoreSessions reloads every chat's history and reserves its name, even
// when the previous process served only reads and no folder ever changed.
func (d *databaseNames) restoreSessions(ctx context.Context, conn db.Handle, inventory func(project string) (workspace.Inventory, error)) error {
	records, err := readDatabaseSessionHistory(ctx, conn)
	if err != nil {
		return err
	}
	projects := map[string]string{}
	names := map[string]string{}
	for session, record := range records {
		if record.Blocked {
			continue
		}
		name := record.Namespace
		if name == "" {
			name = projects[record.Project]
		}
		if name == "" {
			inv, err := inventory(record.Project)
			if err != nil {
				record.Blocked = true
				records[session] = record
				continue
			}
			name = inv.AvailableNamespace()
			projects[record.Project] = name
		}
		names[session] = name
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.history = records
	for session, name := range names {
		d.reserveLocked(records[session].Project, session, name)
	}
	return nil
}

func (d *databaseNames) release(ctx context.Context, conn db.Handle, session string) error {
	d.mu.Lock()
	_, stored := d.history[session]
	d.mu.Unlock()
	if stored {
		key := historyPrefix + session
		if _, err := conn.ExecContext(ctx, `DELETE FROM store_meta WHERE key=? OR (key>=? AND key<?)`, key, key+"/", key+"0"); err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.history, session)
	for project, names := range d.namespaces {
		delete(names, session)
		if len(names) == 0 {
			delete(d.namespaces, project)
		}
	}
	return nil
}

// record stores what a folder change does to each chat's names in the change's
// own transaction. Call the returned function after that transaction commits.
func (d *databaseNames) record(ctx context.Context, q *db.Queries, before, after *Project) (func(), error) {
	type current struct {
		name  string
		state databaseHistory
	}
	d.mu.Lock()
	sessions := make(map[string]current, len(d.namespaces[before.ID]))
	for session, name := range d.namespaces[before.ID] {
		sessions[session] = current{name, d.history[session]}
	}
	d.mu.Unlock()
	pending := map[string]databaseHistory{}
	for session, now := range sessions {
		if now.state.Blocked {
			continue
		}
		next, dirty, err := persistDatabaseHistoryChanges(ctx, q, now.state, now.name, before, after, session)
		if err != nil {
			return nil, err
		}
		if dirty {
			pending[session] = next
		}
	}
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.history == nil {
			d.history = map[string]databaseHistory{}
		}
		for session, state := range pending {
			if state.known == nil {
				state.known = map[spelling]bool{}
			}
			for _, c := range state.Changes[d.history[session].Count:] {
				state.known[spelling{c.ID, c.Label, c.Detached}] = true
			}
			d.history[session] = state
		}
	}, nil
}
