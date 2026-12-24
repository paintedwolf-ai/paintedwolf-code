package testdbseed

import (
	"context"
	"database/sql"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

type rowStore interface {
	store
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// InsertRow stores values and fills the key and the other required columns with
// a number, which must differ from that of earlier rows. The caller has relaxed
// the constraints that ask for more.
func InsertRow(t testing.TB, database rowStore, table string, number int, values map[string]any) {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT name FROM pragma_table_info(?) WHERE pk > 0 OR ("notnull" = 1 AND dflt_value IS NULL)`, table)
	testutil.FailErr(t, "read the columns of "+table, err)
	defer func() { _ = rows.Close() }()
	row := maps.Clone(values)
	for rows.Next() {
		var column string
		testutil.FailErr(t, "scan a column of "+table, rows.Scan(&column))
		if _, set := row[column]; !set {
			row[column] = strconv.Itoa(number)
		}
	}
	testutil.FailErr(t, "list the columns of "+table, rows.Err())
	testutil.FailErr(t, "close the columns of "+table, rows.Close())
	columns, args := slices.Sorted(maps.Keys(row)), []any{}
	for _, column := range columns {
		args = append(args, row[column])
	}
	_, err = database.ExecContext(t.Context(), `INSERT INTO "`+table+`" ("`+strings.Join(columns, `", "`)+`") VALUES (?`+strings.Repeat(", ?", len(columns)-1)+`)`, args...)
	testutil.FailErr(t, "insert into "+table, err)
}
