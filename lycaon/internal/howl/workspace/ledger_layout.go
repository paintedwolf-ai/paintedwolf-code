package workspace

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
)

// errUnknownLedgerLayout reports a valid SQLite ledger whose tables or columns
// do not match this build's layout definition.
var errUnknownLedgerLayout = corrupt("unrecognized ledger layout, recovery required")

type ledgerColumn struct {
	name       string
	sqlType    string
	collate    string
	notNull    bool
	defaultVal string
	check      string
	pk         int
}

type ledgerTable struct {
	name     string
	columns  []ledgerColumn
	transfer bool
}

// ledgerLayout is the single definition of the saved ledger schema, used for
// creation, structural recognition on the live SQLite connection, and explicit
// column transfers between memory and disk.
var ledgerLayout = []ledgerTable{
	{
		name: "activations",
		columns: []ledgerColumn{
			{name: "database_key", sqlType: "TEXT", pk: 1},
			{name: "ready", sqlType: "INTEGER", notNull: true, check: "ready IN (0,1)"},
		},
	},
	{
		name: "namespaces",
		columns: []ledgerColumn{
			{name: "scope", sqlType: "TEXT", pk: 1},
			{name: "name", sqlType: "TEXT", notNull: true},
		},
		transfer: true,
	},
	{
		name: "generations",
		columns: []ledgerColumn{
			{name: "scope", sqlType: "TEXT", pk: 1},
			{name: "epoch", sqlType: "INTEGER", notNull: true},
		},
		transfer: true,
	},
	{
		name: "reservations",
		columns: []ledgerColumn{
			{name: "scope", sqlType: "TEXT", notNull: true, pk: 1},
			{name: "name", sqlType: "TEXT", collate: "NOCASE", notNull: true, pk: 2},
			{name: "holder", sqlType: "TEXT", notNull: true},
		},
		transfer: true,
	},
	{
		name: "incarnations",
		columns: []ledgerColumn{
			{name: "scope", sqlType: "TEXT", notNull: true, pk: 1},
			{name: "holder", sqlType: "TEXT", notNull: true, pk: 2},
			{name: "retired", sqlType: "INTEGER", notNull: true, defaultVal: "0"},
		},
		transfer: true,
	},
}

func (t ledgerTable) createSQL() string {
	defs := make([]string, 0, len(t.columns)+1)
	var pkCols []string
	for _, col := range t.columns {
		var b strings.Builder
		b.WriteString(col.name)
		b.WriteByte(' ')
		b.WriteString(col.sqlType)
		if col.collate != "" {
			b.WriteString(" COLLATE ")
			b.WriteString(col.collate)
		}
		if col.notNull {
			b.WriteString(" NOT NULL")
		}
		if col.defaultVal != "" {
			b.WriteString(" DEFAULT ")
			b.WriteString(col.defaultVal)
		}
		if col.check != "" {
			b.WriteString(" CHECK(")
			b.WriteString(col.check)
			b.WriteByte(')')
		}
		defs = append(defs, b.String())
		if col.pk > 0 {
			for len(pkCols) < col.pk {
				pkCols = append(pkCols, "")
			}
			pkCols[col.pk-1] = col.name
		}
	}
	if len(pkCols) > 0 {
		defs = append(defs, "PRIMARY KEY("+strings.Join(pkCols, ", ")+")")
	}
	return "CREATE TABLE " + t.name + " (" + strings.Join(defs, ", ") + ")"
}

func (t ledgerTable) transferSQL(from, to string) (string, error) {
	if !validLedgerSchema(from) || !validLedgerSchema(to) {
		return "", unreadable("invalid ledger schema")
	}
	cols := make([]string, len(t.columns))
	incoming := make([]string, len(t.columns))
	join := make([]string, len(t.columns))
	for i, col := range t.columns {
		cols[i] = col.name
		incoming[i] = "incoming." + col.name
		join[i] = "incoming." + col.name + " = current." + col.name
	}
	// #nosec G202 -- Schema names are validated against the closed allowlist and table/column names come from ledgerLayout.
	return "INSERT OR REPLACE INTO " + to + "." + t.name + " (" + strings.Join(cols, ", ") + ")" +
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

func validLedgerSchema(schema string) bool {
	return schema == "main" || schema == "durable"
}

func listLedgerTables(ctx context.Context, q sqlQuerier, schema string) ([]string, bool, error) {
	// #nosec G202 -- schema is validated against the closed main/durable allowlist by recognizeLedgerLayout.
	rows, err := q.QueryContext(ctx, "SELECT type, name FROM "+schema+".sqlite_schema WHERE name NOT LIKE 'sqlite_%'")
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()
	var found []string
	foreign := false
	for rows.Next() {
		var kind, name string
		if err := rows.Scan(&kind, &name); err != nil {
			return nil, false, err
		}
		if kind != "table" {
			foreign = true
			continue
		}
		found = append(found, name)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return found, foreign, rows.Close()
}

// recognizeLedgerLayout verifies that schema on the active SQLite connection
// has the exact tables and columns declared by ledgerLayout. Actual read and
// I/O errors are returned unchanged; structural mismatches return
// errUnknownLedgerLayout.
func recognizeLedgerLayout(ctx context.Context, q sqlQuerier, schema string) error {
	if !validLedgerSchema(schema) {
		return unreadable("invalid ledger schema")
	}
	found, foreign, err := listLedgerTables(ctx, q, schema)
	if err != nil {
		return err
	}
	if foreign || len(found) != len(ledgerLayout) {
		return errUnknownLedgerLayout
	}
	expected := make([]string, len(ledgerLayout))
	for i, table := range ledgerLayout {
		expected[i] = table.name
	}
	slices.Sort(found)
	slices.Sort(expected)
	if !slices.Equal(found, expected) {
		return errUnknownLedgerLayout
	}
	for _, table := range ledgerLayout {
		if err := recognizeLedgerTable(ctx, q, schema, table); err != nil {
			return err
		}
	}
	return nil
}

func recognizeLedgerTable(ctx context.Context, q sqlQuerier, schema string, table ledgerTable) error {
	// #nosec G202 -- schema is validated against the closed main/durable allowlist and table.name comes from ledgerLayout.
	rows, err := q.QueryContext(ctx, fmt.Sprintf("PRAGMA %s.table_info('%s')", schema, table.name))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	idx := 0
	matched := true
	for rows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return err
		}
		if idx >= len(table.columns) {
			matched = false
			idx++
			continue
		}
		want := table.columns[idx]
		dfltMatch := (want.defaultVal == "" && !dflt.Valid) || (want.defaultVal != "" && dflt.Valid && dflt.String == want.defaultVal)
		if cid != idx || name != want.name || !strings.EqualFold(colType, want.sqlType) || (notNull != 0) != want.notNull || !dfltMatch || pk != want.pk {
			matched = false
		}
		idx++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if !matched || idx != len(table.columns) {
		return errUnknownLedgerLayout
	}
	return nil
}
