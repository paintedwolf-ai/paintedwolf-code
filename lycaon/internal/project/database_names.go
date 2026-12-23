package project

import (
	"context"
	"database/sql"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// databaseNames keeps the names chats use for their databases, and the folder
// names a chat has already seen, so neither is given a second meaning. The
// registry's rootVarMu guards it.
type databaseNames struct {
	history    map[string]databaseHistory   // by session
	namespaces map[string]map[string]string // by project, then session
	epochs     map[string]uint64            // by root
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
	d.epochs = epochs
	return nil
}

func (d *databaseNames) labels(project string) []string {
	var labels []string
	for _, name := range d.namespaces[project] {
		labels = append(labels, name)
	}
	return labels
}

// reserved adds the project's database names to its retired variables.
func (d *databaseNames) reserved(project string, retired map[string]struct{}) map[string]struct{} {
	for _, name := range d.namespaces[project] {
		if retired == nil {
			retired = make(map[string]struct{})
		}
		retired[name] = struct{}{}
	}
	return retired
}

func (d *databaseNames) reserve(project, session, name string) {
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
	if state := d.history[session]; state.Namespace != "" && state.Namespace != name {
		state.Blocked = true
		d.history[session] = state
		return
	}
	d.reserve(project, session, name)
}

// restoreSessions reloads authority epochs and every chat's history and reserves its name, even
// when the previous process served only reads and no folder ever changed.
func (d *databaseNames) restoreSessions(ctx context.Context, conn db.Handle, inventory func(project string) (workspace.Inventory, error)) error {
	if err := d.restoreEpochs(ctx, conn); err != nil {
		return err
	}
	records, err := readDatabaseSessionHistory(ctx, conn)
	if err != nil {
		return err
	}
	d.history = records
	projects := map[string]string{}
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
		d.reserve(record.Project, session, name)
	}
	return nil
}

func (d *databaseNames) release(ctx context.Context, conn db.Handle, session string) error {
	if _, ok := d.history[session]; ok {
		key := historyPrefix + session
		if _, err := conn.ExecContext(ctx, `DELETE FROM store_meta WHERE key=? OR (key>=? AND key<?)`, key, key+"/", key+"0"); err != nil {
			return err
		}
		delete(d.history, session)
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
	pending := map[string]databaseHistory{}
	for session, name := range d.namespaces[before.ID] {
		state := d.history[session]
		if state.Blocked {
			continue
		}
		next, dirty, err := persistDatabaseHistoryChanges(ctx, q, state, name, before, after, session)
		if err != nil {
			return nil, err
		}
		if dirty {
			pending[session] = next
		}
	}
	return func() {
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
