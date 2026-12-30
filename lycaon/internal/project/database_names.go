package project

import (
	"context"
	"database/sql"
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
	// unnamed holds restored chats by project until its folders are first read.
	unnamed map[string]map[string]struct{}
}

// authorityPrefix keys each root's authority epoch. It is saved with the
// change that advances it: an epoch that restarted at zero would match
// approvals given for an earlier name.
const authorityPrefix = "workspace-authority/v1/"

// advanceEpoch ends every authority issued for a root before its name or path
// changed, in the change's own transaction. Call the returned function after
// that transaction commits.
func (d *databaseNames) advanceEpoch(ctx context.Context, tx *sql.Tx, rootID string) (func(), error) {
	var epoch uint64
	if err := tx.QueryRowContext(ctx, `INSERT INTO store_meta(key,value) VALUES(?,'1')
 ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(value AS INTEGER)+1 AS TEXT) RETURNING CAST(value AS INTEGER)`, authorityPrefix+rootID).Scan(&epoch); err != nil {
		return nil, err
	}
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		if d.epochs == nil {
			d.epochs = make(map[string]uint64)
		}
		d.epochs[rootID] = epoch
	}, nil
}

func (d *databaseNames) restoreEpochs(ctx context.Context, conn db.Handle) error {
	rows, err := conn.QueryContext(ctx, `SELECT substr(key,length(?1)+1),CAST(value AS INTEGER) FROM store_meta WHERE key GLOB ?1||'*'`, authorityPrefix)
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
	if err := rows.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.epochs = epochs
	return nil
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

func (d *databaseNames) project(session string) (string, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	state, ok := d.history[session]
	return state.Project, ok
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
	delete(d.unnamed[project], session)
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

// restoreSessions reloads authority epochs and every chat's history. A chat
// whose history records no name gets one from nameChats.
func (d *databaseNames) restoreSessions(ctx context.Context, conn db.Handle) error {
	if err := d.restoreEpochs(ctx, conn); err != nil {
		return err
	}
	records, err := readDatabaseSessionHistory(ctx, conn)
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.history = records
	d.unnamed = make(map[string]map[string]struct{})
	for session, record := range records {
		switch {
		case record.Blocked:
		case record.Namespace != "":
			d.reserveLocked(record.Project, session, record.Namespace)
		default:
			if d.unnamed[record.Project] == nil {
				d.unnamed[record.Project] = make(map[string]struct{})
			}
			d.unnamed[record.Project][session] = struct{}{}
		}
	}
	return nil
}

// nameChats reserves name for the project's restored chats that have none.
func (d *databaseNames) nameChats(project, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for session := range d.unnamed[project] {
		d.reserveLocked(project, session, name)
	}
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
	for _, sessions := range d.unnamed {
		delete(sessions, session)
	}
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
