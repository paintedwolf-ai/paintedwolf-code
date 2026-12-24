package workspace

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/howl/shell"
)

// Ledger uses a dedicated private SQLite handle owned and cleared by the
// session owner. Its name reservations survive renames and detachments.
type Ledger struct{ db *sql.DB }

func OpenLedger(ctx context.Context, db *sql.DB) (*Ledger, error) {
	if db == nil {
		return nil, unreadable("missing ledger")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
 CREATE TABLE IF NOT EXISTS activations (owner TEXT PRIMARY KEY,ready INTEGER NOT NULL CHECK(ready IN (0,1)));
 CREATE TABLE IF NOT EXISTS reviews (
    owner TEXT NOT NULL, authority TEXT NOT NULL, plan TEXT PRIMARY KEY, target TEXT NOT NULL,
    state TEXT NOT NULL, payload BLOB NOT NULL, hunks INTEGER NOT NULL
 );
 CREATE INDEX IF NOT EXISTS reviews_owner ON reviews(owner,authority,state);
 CREATE TABLE IF NOT EXISTS namespaces (scope TEXT PRIMARY KEY,name TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS generations (
   scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL
 );
 CREATE TABLE IF NOT EXISTS reservations (
   scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, owner TEXT NOT NULL,
   PRIMARY KEY(scope,name)
 );
 CREATE TABLE IF NOT EXISTS incarnations (
   scope TEXT NOT NULL, owner TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0,
   PRIMARY KEY(scope,owner)
 );`); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Ledger{db: db}, nil
}

type mapping struct {
	entries   []Entry
	records   Entry
	namespace string
}

func (inv Inventory) AvailableNamespace() string {
	name := "db"
	for i := 2; inv.occupied(name); i++ {
		name = fmt.Sprintf("db_%d", i)
	}
	return name
}

func namespace(ctx context.Context, tx *sql.Tx, scope string, inv Inventory) (string, error) {
	var name string
	err := tx.QueryRowContext(ctx, "SELECT name FROM namespaces WHERE scope=?", scope).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		name = inv.Namespace
		if name == "" {
			name = inv.AvailableNamespace()
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO namespaces VALUES(?,?)", scope, name)
	}
	if err != nil {
		return "", err
	}
	if !validNamespace.MatchString(name) || inv.occupied(name) || inv.Namespace != "" && name != inv.Namespace {
		return "", damaged("conflicting database namespace")
	}
	return name, nil
}

func (l *Ledger) resolve(ctx context.Context, inv Inventory) (*mapping, error) {
	if inv.Generation < 0 {
		return nil, unreadable("invalid registry generation")
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	scope := opaque(inv.Scope.Project, inv.Scope.Session)
	// Reserve the records entry before any root label, current or retired.
	records, err := reserveRecords(ctx, tx, scope)
	if err != nil {
		return nil, err
	}
	var previous int64
	if err := tx.QueryRowContext(ctx, "SELECT epoch FROM generations WHERE scope=?", scope).Scan(&previous); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	for _, change := range inv.Changes {
		if change.Generation <= previous {
			continue
		}
		if change.Generation > inv.Generation || change.ID == "" {
			return nil, damaged("invalid name history")
		}
		key := opaque(scope, change.ID)
		if _, err := reserve(ctx, tx, scope, key, change.Label); err != nil {
			return nil, err
		}
		if change.Detached {
			if _, err := tx.ExecContext(ctx, `INSERT INTO incarnations VALUES(?,?,1) ON CONFLICT(scope,owner) DO UPDATE SET retired=1`, scope, key); err != nil {
				return nil, err
			}
		}
	}
	updated, err := tx.ExecContext(ctx, `INSERT INTO generations VALUES(?,?)
 ON CONFLICT(scope) DO UPDATE SET epoch=excluded.epoch WHERE epoch<=excluded.epoch`, scope, inv.Generation)
	if err != nil {
		return nil, err
	}
	if n, err := updated.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, damaged("ledger is newer than the registry")
	}
	ns, err := namespace(ctx, tx, scope, inv)
	if err != nil {
		return nil, err
	}
	active, err := activeIDs(ctx, tx, scope)
	if err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(inv.Roots))
	seen := map[string]bool{}
	for _, r := range inv.Roots {
		key := opaque(scope, r.ID)
		if r.ID == "" || r.Authority == "" || seen[key] {
			return nil, unreadable("invalid root in inventory")
		}
		seen[key] = true
		if active[key] {
			delete(active, key)
		} else {
			// A duplicate retired ID is an invariant violation. Never resurrect it.
			if _, err := tx.ExecContext(ctx, "INSERT INTO incarnations(scope,owner) VALUES(?,?)", scope, key); err != nil {
				return nil, err
			}
		}
		name, err := reserve(ctx, tx, scope, key, r.Label)
		if err != nil {
			return nil, err
		}
		if r.Visible {
			entries = append(entries, Entry{Key: opaque(key, inv.Scope.Actor), Name: name, Label: r.Label, root: r})
		}
	}
	for key := range active {
		if _, err := tx.ExecContext(ctx, "UPDATE incarnations SET retired=1 WHERE scope=? AND owner=?", scope, key); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &mapping{entries: entries, records: Entry{Key: opaque(records, inv.Scope.Actor), Name: RecordsName, records: true}, namespace: ns}, nil
}

// reserveRecords fails closed rather than suffixing: the records operand is
// the same in every session. opaque length-prefixes each part, so this
// three-part owner key never equals a root's two-part key.
func reserveRecords(ctx context.Context, tx *sql.Tx, scope string) (string, error) {
	key := opaque(scope, "", RecordsName)
	if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO reservations VALUES(?,?,?)", scope, RecordsName, key); err != nil {
		return "", err
	}
	var owner string
	if err := tx.QueryRowContext(ctx, "SELECT owner FROM reservations WHERE scope=? AND name=?", scope, RecordsName).Scan(&owner); err != nil {
		return "", err
	}
	if owner != key {
		return "", damaged("records name belongs to another database")
	}
	return key, nil
}

func activeIDs(ctx context.Context, tx *sql.Tx, scope string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, "SELECT owner FROM incarnations WHERE scope=? AND retired=0", scope)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ids := map[string]bool{}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		ids[k] = true
	}
	return ids, rows.Err()
}

func reserve(ctx context.Context, tx *sql.Tx, scope, key, label string) (string, error) {
	name, err := basename(label, key)
	if err != nil {
		return "", err
	}
	stem, forcedSuffix := safeRootBase(name)
	start := 0
	if forcedSuffix {
		start = 1
	}
	for i := start; i < start+32; i++ {
		candidate := stem + ".db"
		if i > 0 {
			prefix := stem
			if len(prefix) > 215 {
				prefix = prefix[:215]
			}
			candidate = fmt.Sprintf("%s~%s-%d.db", prefix, key[:16], i)
		}
		if ReservedOperand(candidate) {
			continue
		}
		_, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO reservations VALUES(?,?,?)", scope, candidate, key)
		if err != nil {
			return "", err
		}
		var owner string
		if err := tx.QueryRowContext(ctx, "SELECT owner FROM reservations WHERE scope=? AND name=?", scope, candidate).Scan(&owner); err != nil {
			return "", err
		}
		if owner == key {
			return candidate, nil
		}
	}
	return "", shell.ErrQuota
}

var validNamespace = regexp.MustCompile("^(?:" + enginepaths.DatabaseVariablePattern + ")$")

// ReadNamespace restores only a verified session reservation before mutation admission.
func ReadNamespace(ctx context.Context, db *sql.DB, project, session string) (string, error) {
	var name string
	if err := db.QueryRowContext(ctx, "SELECT name FROM namespaces WHERE scope=?", opaque(project, session)).Scan(&name); err != nil {
		return "", err
	}
	if !validNamespace.MatchString(name) {
		return "", damaged("invalid stored namespace")
	}
	return name, nil
}

// NamespaceName identifies possible stale, unset database variables.
func NamespaceName(name string) bool { return validNamespace.MatchString(name) }
