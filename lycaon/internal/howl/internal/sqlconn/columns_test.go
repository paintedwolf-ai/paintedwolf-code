package sqlconn

import (
	"testing"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStatementColumnsComeFromTheRunningStatement(t *testing.T) {
	c := connection(t, sqlite.NewPrivateDriver())
	_, err := c.ExecContext(t.Context(), "CREATE TABLE notes(id TEXT, body TEXT)")
	testutil.FailErr(t, "create", err)
	var got [][]sqlite.ColumnInfo
	testutil.FailErr(t, "register", Access(c, func(raw Control) error {
		raw.SetStatementColumns(func(info []sqlite.ColumnInfo) { got = append(got, info) })
		return nil
	}))
	rows, err := c.QueryContext(t.Context(), "SELECT id, body AS text, lower(id), 'x' FROM notes")
	testutil.FailErr(t, "query", err)
	defer func() { testutil.FailErr(t, "close", rows.Close()) }()
	testutil.FailErr(t, "read", rows.Err())
	if len(got) != 1 || len(got[0]) != 4 {
		t.Fatalf("columns = %+v, want one report of four columns", got)
	}
	for i, origin := range []string{"id", "body", "", ""} {
		table, db := "notes", "main"
		if origin == "" {
			table, db = "", ""
		}
		if col := got[0][i]; col.OriginName != origin || col.TableName != table || col.DatabaseName != db {
			t.Errorf("column %d = %+v, want origin %s.%s.%s", i, col, db, table, origin)
		}
	}
}
