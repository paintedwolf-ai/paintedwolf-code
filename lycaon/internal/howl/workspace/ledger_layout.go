package workspace

import (
	"context"
	"database/sql"
	"slices"
	"sync"
)

// errUnknownLedgerLayout reports a valid SQLite ledger whose catalog does not
// match the exact closed layout produced by this build's creation DDL.
var errUnknownLedgerLayout = corrupt("unrecognized ledger layout, recovery required")

type ledgerTable struct {
	name string
	ddl  string
}

// ledgerLayout is the single definition of the saved ledger schema, used for
// creation and exact catalog recognition on the live SQLite connection.
var ledgerLayout = []ledgerTable{
	{
		name: "activations",
		ddl:  "CREATE TABLE activations (database_key TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)))",
	},
	{
		name: "namespaces",
		ddl:  "CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL)",
	},
	{
		name: "generations",
		ddl:  "CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL)",
	},
	{
		name: "reservations",
		ddl:  "CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, holder TEXT NOT NULL, PRIMARY KEY(scope, name))",
	},
	{
		name: "incarnations",
		ddl:  "CREATE TABLE incarnations (scope TEXT NOT NULL, holder TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope, holder))",
	},
}

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type ledgerCatalogEntry struct {
	kind    string
	name    string
	tblName string
	sql     string
}

type compiledLedgerLayout struct {
	catalog []ledgerCatalogEntry
}

var (
	compiledLedgerOnce sync.Once
	compiledLedgerData compiledLedgerLayout
	compiledLedgerErr  error
)

func compiledLedger() (compiledLedgerLayout, error) {
	compiledLedgerOnce.Do(func() {
		compiledLedgerData, compiledLedgerErr = buildCompiledLedger()
	})
	return compiledLedgerData, compiledLedgerErr
}

func buildCompiledLedger() (compiledLedgerLayout, error) {
	db, err := memoryDB()
	if err != nil {
		return compiledLedgerLayout{}, err
	}
	defer func() { _ = db.Close() }()
	ctx := context.Background()
	for _, table := range ledgerLayout {
		if _, err := db.ExecContext(ctx, table.ddl); err != nil {
			return compiledLedgerLayout{}, err
		}
	}
	catalog, err := readLedgerCatalog(ctx, db, "main")
	if err != nil {
		return compiledLedgerLayout{}, err
	}
	return compiledLedgerLayout{catalog: catalog}, nil
}

func expectedLedgerCatalog() ([]ledgerCatalogEntry, error) {
	layout, err := compiledLedger()
	if err != nil {
		return nil, err
	}
	return layout.catalog, nil
}


func validLedgerSchema(schema string) bool {
	return schema == "main" || schema == "durable"
}

func readLedgerCatalog(ctx context.Context, q sqlQuerier, schema string) ([]ledgerCatalogEntry, error) {
	// #nosec G202 -- schema is validated against the closed main/durable allowlist by callers.
	rows, err := q.QueryContext(ctx, "SELECT type, name, tbl_name, COALESCE(sql, '') FROM "+schema+".sqlite_schema ORDER BY type, name, tbl_name, COALESCE(sql, '')")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var entries []ledgerCatalogEntry
	for rows.Next() {
		var entry ledgerCatalogEntry
		if err := rows.Scan(&entry.kind, &entry.name, &entry.tblName, &entry.sql); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return entries, rows.Close()
}

// recognizeLedgerLayout verifies that schema on the active SQLite connection
// has the exact closed catalog entries produced by ledgerLayout. Actual read
// and I/O errors are returned unchanged; any catalog mismatch returns
// errUnknownLedgerLayout.
func recognizeLedgerLayout(ctx context.Context, q sqlQuerier, schema string) error {
	if !validLedgerSchema(schema) {
		return unreadable("invalid ledger schema")
	}
	actual, err := readLedgerCatalog(ctx, q, schema)
	if err != nil {
		return err
	}
	expected, err := expectedLedgerCatalog()
	if err != nil {
		return err
	}
	if !slices.Equal(actual, expected) {
		return errUnknownLedgerLayout
	}
	return nil
}
