package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// WatchRevisionConfig configures transactional revision-row and wake-work
// recording on a database writer connection.
type WatchRevisionConfig struct {
	StoreName string
	// WatchedTables is the set of main-database tables whose writes advance
	// watch_table_revisions and enqueue durable watch_wake_work rows inside
	// the committing transaction.
	WatchedTables map[string]bool
	// OnWakeHint is invoked ONLY after the committing transaction returns nil.
	// It is a hint to drain watch_wake_work; losing it never loses an advance.
	OnWakeHint func(entries []WakeHintEntry)
}

// WakeHintEntry identifies one table revision advanced by a committed transaction.
type WakeHintEntry struct {
	Store    string
	Table    string
	Revision int64
}

// WakeWorkRow is one durable row in watch_wake_work awaiting scheduler drain.
type WakeWorkRow struct {
	ID             int64
	Store          string
	Table          string
	Revision       int64
	AdvanceKind    string
	CausalWatchIDs []string
	CreatedAt      string
}

type causalAncestryKey struct{}

// WithCausalWatchIDs attaches causal watch ancestry IDs to ctx so any watched
// table write committed under ctx stamps them on its durable wake-work row.
func WithCausalWatchIDs(ctx context.Context, ids []string) context.Context {
	if len(ids) == 0 {
		return ctx
	}
	cp := make([]string, len(ids))
	copy(cp, ids)
	slices.Sort(cp)
	cp = slices.Compact(cp)
	return context.WithValue(ctx, causalAncestryKey{}, cp)
}

func causalWatchIDsFromContext(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	ids, _ := ctx.Value(causalAncestryKey{}).([]string)
	return ids
}

type revisionTracker struct {
	mu            sync.RWMutex
	storeName     string
	watchedTables map[string]bool
	onWakeHint    func([]WakeHintEntry)
}

func newRevisionTracker(cfg *WatchRevisionConfig) *revisionTracker {
	if cfg == nil || len(cfg.WatchedTables) == 0 {
		return nil
	}
	store := strings.TrimSpace(cfg.StoreName)
	if store == "" {
		store = "main"
	}
	tables := make(map[string]bool, len(cfg.WatchedTables))
	for k, v := range cfg.WatchedTables {
		if v {
			tables[strings.ToLower(strings.TrimSpace(k))] = true
		}
	}
	if len(tables) == 0 {
		return nil
	}
	return &revisionTracker{
		storeName:     store,
		watchedTables: tables,
		onWakeHint:    cfg.OnWakeHint,
	}
}

func (rt *revisionTracker) isWatched(table string) bool {
	if rt == nil {
		return false
	}
	low := strings.ToLower(table)
	if low == "watch_table_revisions" || low == "watch_wake_work" {
		return false
	}
	rt.mu.RLock()
	ok := rt.watchedTables[low]
	rt.mu.RUnlock()
	return ok
}

func (rt *revisionTracker) watchedFromWrites(writes []TableWrite) []string {
	if rt == nil || len(writes) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, w := range writes {
		low := strings.ToLower(w.Table)
		if !seen[low] && rt.isWatched(low) {
			seen[low] = true
			out = append(out, low)
		}
	}
	slices.Sort(out)
	return out
}

// isConnectionControlSQL reports statements that SQLite forbids inside an
// explicit transaction (PRAGMA, VACUUM, ATTACH, DETACH, or explicit tx control).
// Every other statement (including WITH writes, prepared writes, and RETURNING
// queries) runs under the common transaction owner driven by the PreUpdateHook
// write set.
func isConnectionControlSQL(query string) bool {
	s := strings.TrimSpace(query)
	for {
		if strings.HasPrefix(s, "--") {
			if idx := strings.IndexByte(s, '\n'); idx >= 0 {
				s = strings.TrimSpace(s[idx+1:])
				continue
			}
			return false
		}
		if strings.HasPrefix(s, "/*") {
			if idx := strings.Index(s, "*/"); idx >= 0 {
				s = strings.TrimSpace(s[idx+2:])
				continue
			}
			return false
		}
		break
	}
	upper := strings.ToUpper(s)
	for _, kw := range []string{"PRAGMA", "VACUUM", "ATTACH", "DETACH", "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE"} {
		if strings.HasPrefix(upper, kw) {
			if len(upper) == len(kw) || upper[len(kw)] == ' ' || upper[len(kw)] == '\t' || upper[len(kw)] == '\n' || upper[len(kw)] == ';' || upper[len(kw)] == '(' {
				return true
			}
		}
	}
	return false
}

// commitObservedTx is the single common transaction commit owner used by
// explicit BeginTx commits and implicit autocommit Exec/Query/Prepared paths.
// It flushes revision bumps and durable wake-work rows from the actual
// PreUpdateHook write set BEFORE committing, rolls back atomically on any
// failure (including deferred constraint failures), and emits wake hints ONLY
// after Commit returns nil.
func (c *workConn) commitObservedTx(ctx context.Context, tx driver.Tx, causalIDs []string) error {
	hints, err := c.flushWatchedRevisions(ctx, causalIDs)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if len(hints) > 0 && c.revTracker != nil && c.revTracker.onWakeHint != nil {
		c.revTracker.onWakeHint(hints)
	}
	return nil
}

// flushWatchedRevisions writes the revision bump and durable wake-work row for
// every watched table in the current open transaction, BEFORE COMMIT.
func (c *workConn) flushWatchedRevisions(ctx context.Context, causalIDs []string) ([]WakeHintEntry, error) {
	if c.revTracker == nil || len(c.writes) == 0 {
		return nil, nil
	}
	tables := c.revTracker.watchedFromWrites(c.writes)
	if len(tables) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	causalJSON := "[]"
	if len(causalIDs) > 0 {
		dedup := append([]string(nil), causalIDs...)
		slices.Sort(dedup)
		dedup = slices.Compact(dedup)
		if b, err := json.Marshal(dedup); err == nil {
			causalJSON = string(b)
		}
	}
	c.flushing = true
	defer func() { c.flushing = false }()

	hints := make([]WakeHintEntry, 0, len(tables))
	for _, tbl := range tables {
		_, err := c.inner.ExecContext(ctx, `
INSERT INTO watch_table_revisions (table_name, revision, updated_at)
VALUES (?1, 1, ?2)
ON CONFLICT(table_name) DO UPDATE SET revision = revision + 1, updated_at = excluded.updated_at`,
			[]driver.NamedValue{
				{Ordinal: 1, Value: tbl},
				{Ordinal: 2, Value: now},
			})
		if err != nil {
			return nil, fmt.Errorf("bump watch_table_revisions for %s: %w", tbl, err)
		}
		rows, err := c.inner.QueryContext(ctx, `SELECT revision FROM watch_table_revisions WHERE table_name = ?1`,
			[]driver.NamedValue{{Ordinal: 1, Value: tbl}})
		if err != nil {
			return nil, fmt.Errorf("read watch_table_revisions for %s: %w", tbl, err)
		}
		var rev int64
		vals := make([]driver.Value, 1)
		if nErr := rows.Next(vals); nErr != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan watch_table_revisions for %s: %w", tbl, nErr)
		}
		if v, ok := vals[0].(int64); ok {
			rev = v
		}
		_ = rows.Close()

		_, err = c.inner.ExecContext(ctx, `
INSERT INTO watch_wake_work (store, table_name, revision, advance_kind, causal_watch_ids_json, created_at)
VALUES (?1, ?2, ?3, 'data', ?4, ?5)`,
			[]driver.NamedValue{
				{Ordinal: 1, Value: c.revTracker.storeName},
				{Ordinal: 2, Value: tbl},
				{Ordinal: 3, Value: rev},
				{Ordinal: 4, Value: causalJSON},
				{Ordinal: 5, Value: now},
			})
		if err != nil {
			return nil, fmt.Errorf("insert watch_wake_work for %s: %w", tbl, err)
		}
		hints = append(hints, WakeHintEntry{
			Store:    c.revTracker.storeName,
			Table:    tbl,
			Revision: rev,
		})
	}
	return hints, nil
}

// ReadTableRevisions reads the current revisions for tables inside an existing
// read transaction so rows and revisions come from one snapshot.
func ReadTableRevisions(ctx context.Context, tx *sql.Tx, tables []string) (map[string]int64, error) {
	out := make(map[string]int64, len(tables))
	for _, tbl := range tables {
		low := strings.ToLower(strings.TrimSpace(tbl))
		if low == "" {
			continue
		}
		out[low] = 0
		var rev int64
		err := tx.QueryRowContext(ctx, `SELECT revision FROM watch_table_revisions WHERE table_name = ?`, low).Scan(&rev)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil {
			out[low] = rev
		}
	}
	return out, nil
}

// DrainWakeWork reads pending wake-work rows in ascending ID order and deletes
// them inside the caller's transaction (so deletion is atomic with recording
// the pending evaluations those rows cause).
func DrainWakeWork(ctx context.Context, tx *sql.Tx, limit int) ([]WakeWorkRow, error) {
	if limit <= 0 {
		limit = 512
	}
	rows, err := tx.QueryContext(ctx, `
SELECT id, store, table_name, revision, advance_kind, causal_watch_ids_json, created_at
FROM watch_wake_work
ORDER BY id ASC
LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []WakeWorkRow
	var maxID int64
	for rows.Next() {
		var r WakeWorkRow
		var causalRaw string
		if err := rows.Scan(&r.ID, &r.Store, &r.Table, &r.Revision, &r.AdvanceKind, &causalRaw, &r.CreatedAt); err != nil {
			return nil, err
		}
		if causalRaw != "" && causalRaw != "[]" {
			_ = json.Unmarshal([]byte(causalRaw), &r.CausalWatchIDs)
		}
		if r.ID > maxID {
			maxID = r.ID
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(out) > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM watch_wake_work WHERE id <= ?`, maxID); err != nil {
			return nil, err
		}
	}
	return out, nil
}
