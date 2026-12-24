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

const insertAudit = "INSERT INTO audit (id) VALUES (?)"
const pruneEvents = "DELETE FROM events WHERE id IN (SELECT id FROM archived)"
const listItems = "SELECT id FROM items JOIN tags ON tags.item = items.id"

func exec(string) {}

func Save() { exec(insertAudit); exec(pruneEvents) }

func Load() string { exec(listItems); return "" }

// ledgerTable names the table a statement in ledger.sql reads.
var ledgerTable = "ledger"

//go:embed ledger.sql
var listLedger string

// Ledger reads a table only through an embedded statement.
func Ledger() string { exec(listLedger); return ledgerTable }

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
