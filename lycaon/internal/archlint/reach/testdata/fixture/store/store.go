package store

import (
	"context"
	_ "embed"
	"encoding/json"
)

type userKey struct{}

type tenantKey struct{}

// WithUser is set and read.
func WithUser(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, userKey{}, id)
}

func User(ctx context.Context) string { s, _ := ctx.Value(userKey{}).(string); return s }

// Tenant reads a key only a test sets.
func Tenant(ctx context.Context) string { s, _ := ctx.Value(tenantKey{}).(string); return s }

// WithTenant is reached by no program.
func WithTenant(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, tenantKey{}, id[:tenantLimit])
}

// tenantLimit is named only by a function no program reaches.
const tenantLimit = 8

// selfNode names only itself, so it does not keep itself alive.
type selfNode struct{ next *selfNode }

const insertAudit = "INSERT INTO audit (id) VALUES (?)"
const pruneEvents = "DELETE FROM events WHERE id IN (SELECT id FROM archived)"
const saveTag = "INSERT INTO tags (item, note) VALUES (?, ?) ON CONFLICT DO UPDATE SET note = excluded.note"
const createCache = `
CREATE TABLE IF NOT EXISTS cache (
	path TEXT PRIMARY KEY,
	size INTEGER NOT NULL, -- read
	hits INTEGER NOT NULL,
	stamp INTEGER NOT NULL CHECK (stamp > 0),
	parent TEXT NOT NULL
)`
const touchCache = "UPDATE cache SET stamp = ?, hits = max(hits, 1) WHERE path = ?"
const readCache = "SELECT size, "
const listItems = "SELECT id FROM items JOIN tags ON tags.item = items.id"
const rebuildTags = "CREATE TABLE tags_rebuild (item TEXT, note TEXT, extra TEXT); ALTER TABLE tags_rebuild RENAME TO tags"
const migrateTags = "ALTER TABLE tags RENAME TO tags_old"

func exec(string) {}

func Save() {
	for _, statement := range []string{insertAudit, pruneEvents, saveTag, createCache, touchCache, rebuildTags, migrateTags} {
		exec(statement)
	}
}

func Load() string { exec(listItems); return Cached("") }

// Cached reads a column that only a part of its statement names.
func Cached(column string) string {
	if column == "" {
		column = "parent"
	}
	exec(readCache + column + " FROM cache")
	return column
}

// ledgerTable names the table a statement in ledger.sql reads.
var ledgerTable = "ledger"

//go:embed ledger.sql
var listLedger string

// Ledger reads a table only through an embedded statement.
func Ledger() string { exec(listLedger); return ledgerTable }

// querySchema declares tables that users read with their own statements.
//
//go:embed query.sql
var querySchema string

// Query creates the queried tables.
func Query() { exec(querySchema) }

type sealed interface{ sealed() }

type impl struct{}

func (impl) sealed() {}

type Repository interface {
	Put()
	Get() string
}

type liveRepo struct{}

func NewLiveRepo() Repository { return &liveRepo{} }

func (*liveRepo) Put()        {}
func (*liveRepo) Get() string { return "" }

// Stats is on a type the program holds in an interface, and nothing calls it.
func (*liveRepo) Stats() {}

// Shape has a method only the encoder calls.
type Shape struct{}

func (Shape) MarshalJSON() ([]byte, error) { return []byte("0"), nil }

func Encode() string { out, _ := json.Marshal(Shape{}); return string(out) }

type phase int

const (
	_ phase = iota
	phaseOne
	phaseTwo
)

func Phase() int { return int(phaseTwo) }

type memoryRepo struct{}

func (*memoryRepo) Put()        {}
func (*memoryRepo) Get() string { return "" }
func (*memoryRepo) Extra()      {}
