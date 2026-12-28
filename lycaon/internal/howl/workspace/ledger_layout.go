package workspace

import (
	"context"
	"database/sql"
	"slices"
	"strings"
	"sync"
)

// errUnknownLedgerLayout reports a valid SQLite ledger whose catalog does not
// match the exact closed layout produced by this build's creation DDL.
var errUnknownLedgerLayout = corrupt("unrecognized ledger layout, recovery required")

type ledgerTable struct {
	name     string
	ddl      string
	transfer bool
}

type ledgerTransfer struct {
	name    string
	columns []string
}

// ledgerLayout is the single definition of the saved ledger schema, used for
// creation, exact catalog recognition on the live SQLite connection, and
// explicit column transfers derived from the created tables.
var ledgerLayout = []ledgerTable{
	{
		name: "activations",
		ddl:  "CREATE TABLE activations (database_key TEXT PRIMARY KEY, ready INTEGER NOT NULL CHECK(ready IN (0,1)))",
	},
	{
		name:     "namespaces",
		ddl:      "CREATE TABLE namespaces (scope TEXT PRIMARY KEY, name TEXT NOT NULL)",
		transfer: true,
	},
	{
		name:     "generations",
		ddl:      "CREATE TABLE generations (scope TEXT PRIMARY KEY, epoch INTEGER NOT NULL)",
		transfer: true,
	},
	{
		name:     "reservations",
		ddl:      "CREATE TABLE reservations (scope TEXT NOT NULL, name TEXT COLLATE NOCASE NOT NULL, holder TEXT NOT NULL, PRIMARY KEY(scope, name))",
		transfer: true,
	},
	{
		name:     "incarnations",
		ddl:      "CREATE TABLE incarnations (scope TEXT NOT NULL, holder TEXT NOT NULL, retired INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(scope, holder))",
		transfer: true,
	},
}

func (t ledgerTransfer) sql(from, to string) (string, error) {
	if !validLedgerSchema(from) || !validLedgerSchema(to) {
		return "", unreadable("invalid ledger schema")
	}
	incoming := make([]string, len(t.columns))
	join := make([]string, len(t.columns))
	for i, col := range t.columns {
		incoming[i] = "incoming." + col
		join[i] = "incoming." + col + " = current." + col
	}
	// #nosec G202 -- Schema names are validated against the closed allowlist and table/column names are derived from ledgerLayout.
	return "INSERT OR REPLACE INTO " + to + "." + t.name + " (" + strings.Join(t.columns, ", ") + ")" +
		" SELECT " + strings.Join(incoming, ", ") +
		" FROM " + from + "." + t.name + " AS incoming" +
		" LEFT JOIN " + to + "." + t.name + " AS current" +
		" ON " + strings.Join(join, " AND ") +
		" WHERE current.scope IS NULL", nil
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
	catalog   []ledgerCatalogEntry
	transfers []ledgerTransfer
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
	var transfers []ledgerTransfer
	for _, table := range ledgerLayout {
		if !table.transfer {
			continue
		}
		cols, err := readTableColumns(ctx, db, table.name)
		if err != nil {
			return compiledLedgerLayout{}, err
		}
		transfers = append(transfers, ledgerTransfer{name: table.name, columns: cols})
	}
	return compiledLedgerLayout{catalog: catalog, transfers: transfers}, nil
}

func readTableColumns(ctx context.Context, q sqlQuerier, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT name FROM pragma_table_info(?) ORDER BY cid", table)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols = append(cols, name)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, unreadable("empty ledger table")
	}
	return cols, rows.Close()
}

func expectedLedgerCatalog() ([]ledgerCatalogEntry, error) {
	layout, err := compiledLedger()
	if err != nil {
		return nil, err
	}
	return layout.catalog, nil
}

func ledgerTransfers() ([]ledgerTransfer, error) {
	layout, err := compiledLedger()
	if err != nil {
		return nil, err
	}
	return layout.transfers, nil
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
