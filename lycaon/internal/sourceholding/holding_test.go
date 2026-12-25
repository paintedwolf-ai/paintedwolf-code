package sourceholding_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourceholding"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Whatever table of the store refuses to lose an object keeps it: collection,
// retention and a copy of the store all see its row.
func TestEveryTableThatKeepsAnObjectHoldsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "close store", testdbfixture.OpenPath(t, path).Close())
	// Rows of one table stand alone here, without the parents they name.
	database, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(0)&_pragma=ignore_check_constraints(1)")
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = database.Close() })
	database.SetMaxOpenConns(1)

	tables := texts(t, database, `SELECT DISTINCT m.name || '.' || f."from" FROM sqlite_master m JOIN pragma_foreign_key_list(m.name) f
		WHERE m.type = 'table' AND f."table" = 'source_blob_objects' AND f.on_delete != 'CASCADE' ORDER BY 1`)
	if len(tables) == 0 {
		t.Fatal("no table keeps an object")
	}
	for i, keeper := range tables {
		table, column, _ := strings.Cut(keeper, ".")
		sha := fmt.Sprintf("%064x", i+1)
		_, err := database.ExecContext(t.Context(), `INSERT INTO source_blob_objects(sha256,size,stored_size,storage_relpath,git_oid_sha1,git_oid_sha256) VALUES(?1,1,1,?1,'','')`, sha)
		testutil.FailErr(t, "store object", err)
		held := func() (held, copied bool) {
			testutil.FailErr(t, "ask who holds the object", database.QueryRowContext(t.Context(),
				`SELECT `+sourceholding.Held("?1")+`, ?1 IN (`+sourceholding.Irreplaceable()+`)`, sha).Scan(&held, &copied))
			return held, copied
		}
		if kept, copied := held(); kept || copied {
			t.Fatalf("%s: an object nobody names is held", table)
		}
		insertKeeper(t, database, table, column, sha)
		if kept, copied := held(); !kept || !copied {
			t.Errorf("%s keeps an object: held = %v, in a copy of the store = %v", table, kept, copied)
		}
	}
}

func insertKeeper(t *testing.T, database *sql.DB, table, column, sha string) {
	t.Helper()
	var names, values []string
	for _, info := range texts(t, database, `SELECT name || ' ' || type FROM pragma_table_info('`+table+`')`) {
		name, kind, _ := strings.Cut(info, " ")
		value := "'holder'"
		switch {
		case name == column:
			value = "'" + sha + "'"
		case kind != "TEXT":
			value = "1"
		}
		names, values = append(names, name), append(values, value)
	}
	_, err := database.ExecContext(t.Context(), `INSERT INTO `+table+`(`+strings.Join(names, ",")+`) VALUES(`+strings.Join(values, ",")+`)`)
	testutil.FailErr(t, "name the object in "+table, err)
}

func texts(t *testing.T, database *sql.DB, query string) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), query)
	testutil.FailErr(t, "read schema", err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var text string
		testutil.FailErr(t, "read schema row", rows.Scan(&text))
		out = append(out, text)
	}
	testutil.FailErr(t, "read schema rows", rows.Err())
	return out
}
