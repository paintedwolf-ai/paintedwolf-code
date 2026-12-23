package project

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/howl/workspace"
)

// Keep lifecycle metadata with the ordinary root transaction. A read-only
// invocation must not initialize private analyst storage to reserve names.
const historyPrefix = "workspace-bindings/v1/"

// Retain unique spellings, never repeating edits. A session exhausting its
// reservation budget fails closed rather than reassigning an old operand.
const maxBindingChanges = 4096
const maxBindingBytes = 4096

type spelling struct {
	ID, Label string
	Detached  bool
}

type databaseHistory struct {
	Project, Session, Namespace string
	Count                       int
	Sum                         string
	Changes                     []workspace.NameChange `json:"-"`
	known                       map[spelling]bool
	Blocked                     bool
}

func (s databaseHistory) key(n int) string {
	return fmt.Sprintf("%s%s/%06d", historyPrefix, s.Session, n)
}
func (s databaseHistory) digest(n int, previous string, row []byte) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%q/%q/%q/%d/%s/%s", s.Project, s.Session, s.Namespace, n, previous, row))))
}

func restoreDatabaseHistory(ctx context.Context, database db.Handle, records map[string]databaseHistory) error {
	rows, err := database.QueryContext(ctx, `SELECT s.scratch_name,m.key,substr(m.value,1,?)
 FROM store_meta m JOIN sessions s ON s.scratch_name=substr(m.key,length(?)+1,10)
 WHERE m.key GLOB ? ORDER BY m.key`, maxBindingBytes+1, historyPrefix, historyPrefix+"*/*")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	sums := map[string]string{}
	for rows.Next() {
		var name, key, raw string
		if err := rows.Scan(&name, &key, &raw); err != nil {
			return err
		}
		state, ok := records[name]
		if !ok || state.Blocked {
			continue
		}
		n := len(state.Changes) + 1
		var change workspace.NameChange
		if n > state.Count || key != state.key(n) || len(raw) > maxBindingBytes || json.Unmarshal([]byte(raw), &change) != nil || change.ID == "" || change.Label == "" || change.Generation < 1 {
			state.Blocked = true
		} else {
			if state.known == nil {
				state.known = map[spelling]bool{}
			}
			state.known[spelling{change.ID, change.Label, change.Detached}] = true
			state.Changes = append(state.Changes, change)
			sums[name] = state.digest(n, sums[name], []byte(raw))
		}
		records[name] = state
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for name, state := range records {
		if len(state.Changes) != state.Count || state.Sum != sums[name] {
			state.Blocked = true
			records[name] = state
		}
	}
	return nil
}

func readDatabaseSessionHistory(ctx context.Context, conn db.Handle) (map[string]databaseHistory, error) {
	rows, err := conn.QueryContext(ctx, `SELECT s.project_id,s.scratch_name,substr(m.value,1,?)
 FROM sessions s LEFT JOIN store_meta m ON m.key=?||s.scratch_name
 WHERE s.scratch_name!='' AND s.parent_session_id IS NULL`, maxBindingBytes+1, historyPrefix)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	records := map[string]databaseHistory{}
	for rows.Next() {
		var project, session string
		var payload sql.NullString
		if err := rows.Scan(&project, &session, &payload); err != nil {
			return nil, err
		}
		record := databaseHistory{Project: project, Session: session}
		if payload.Valid && (len(payload.String) > maxBindingBytes || json.Unmarshal([]byte(payload.String), &record) != nil || record.Count < 0 || record.Count > maxBindingChanges || record.Project != project || record.Session != session || !workspace.NamespaceName(record.Namespace)) {
			record = databaseHistory{Project: project, Session: session, Blocked: true}
		}
		records[session] = record
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := restoreDatabaseHistory(ctx, conn, records); err != nil {
		return nil, err
	}
	return records, nil
}

func (r *SQLRegistry) RestoreDatabaseSessions(ctx context.Context) error {
	r.rootVarMu.Lock()
	defer r.rootVarMu.Unlock()
	if err := r.restoreDatabaseEpochsLocked(ctx); err != nil {
		return err
	}
	records, err := readDatabaseSessionHistory(ctx, r.db)
	if err != nil {
		return err
	}
	r.databaseHistory = records
	// Reserve before the first post-restart mutation, even when the previous
	// process served only reads and there has never been a root transition.
	projects := map[string]string{}
	for name, record := range records {
		if record.Blocked {
			continue
		}
		ns := record.Namespace
		if ns == "" {
			ns = projects[record.Project]
			if ns == "" {
				p, err := r.Get(ctx, record.Project)
				if err != nil || p == nil {
					record.Blocked = true
					records[name] = record
					continue
				}
				inv := workspace.Inventory{Retired: r.retiredVariablesLocked(p.ID)}
				for _, root := range p.Roots {
					inv.Roots = append(inv.Roots, workspace.Root{ID: root.ID, Label: root.Label, Variable: root.Variable})
				}
				ns = inv.AvailableNamespace()
				projects[p.ID] = ns
			}
		}
		r.reserveDatabaseLocked(record.Project, name, ns)
	}
	return nil
}

func persistDatabaseHistoryChanges(ctx context.Context, q *db.Queries, state databaseHistory, ns string, before, after *Project, session string) (databaseHistory, bool, error) {
	dirty := state.Namespace == ""
	state.Namespace, state.Project, state.Session = ns, before.ID, session
	for _, root := range before.Roots {
		next, ok := rootByID(after.Roots, root.ID)
		if ok && root.Label == next.Label {
			continue
		}
		if state.known[spelling{root.ID, root.Label, !ok}] {
			continue
		}
		dirty = true
		change := workspace.NameChange{ID: root.ID, Label: root.Label, Generation: int64(after.RootsGeneration), Detached: !ok}
		raw, err := json.Marshal(change)
		if err != nil {
			return state, false, err
		}
		if len(raw) > maxBindingBytes || state.Count >= maxBindingChanges {
			state.Blocked = true
			break
		}
		state.Count++
		state.Sum = state.digest(state.Count, state.Sum, raw)
		state.Changes = append(state.Changes, change)
		if err := q.UpsertStoreMeta(ctx, db.UpsertStoreMetaParams{Key: state.key(state.Count), Value: string(raw)}); err != nil {
			return state, false, err
		}
	}
	if !dirty {
		return state, false, nil
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return state, false, err
	}
	if err := q.UpsertStoreMeta(ctx, db.UpsertStoreMetaParams{Key: historyPrefix + session, Value: string(raw)}); err != nil {
		return state, false, err
	}
	return state, true, nil
}

func (r *SQLRegistry) recordDatabaseHistory(ctx context.Context, tx *sql.Tx, before, after *Project) (func(), error) {
	pending := map[string]databaseHistory{}
	q := r.queries.WithTx(tx)
	for session, ns := range r.databaseNamespaces[before.ID] {
		state := r.databaseHistory[session]
		if state.Blocked {
			continue
		}
		next, dirty, err := persistDatabaseHistoryChanges(ctx, q, state, ns, before, after, session)
		if err != nil {
			return nil, err
		}
		if dirty {
			pending[session] = next
		}
	}
	return func() {
		if r.databaseHistory == nil {
			r.databaseHistory = map[string]databaseHistory{}
		}
		for name, state := range pending {
			if state.known == nil {
				state.known = map[spelling]bool{}
			}
			for _, c := range state.Changes[r.databaseHistory[name].Count:] {
				state.known[spelling{c.ID, c.Label, c.Detached}] = true
			}
			r.databaseHistory[name] = state
		}
	}, nil
}
