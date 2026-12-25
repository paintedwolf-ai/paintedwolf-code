package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants/sqlschema"
)

func TestSQLArguments(t *testing.T) {
	t.Parallel()
	const file = "internal/db/use.go"
	const context = "production-sql-uses-context-apis"
	const store = "store-layer-has-no-hand-written-sql"
	stores := map[string]string{
		"lycaon/internal/db/db.go": `package db
type Store struct{}
func (Store) ExecContext(any, string) {}
func (Store) QueryContext(any, string) {}
func (Store) QueryRowContext(any, string) {}
type DBTX interface {
 ExecContext(any, string)
 QueryContext(any, string)
 QueryRowContext(any, string)
}
`,
		"lycaon/internal/findings/f.go":      "package findings\n",
		"lycaon/internal/hitl/h.go":          "package hitl\n",
		"lycaon/internal/progress/p.go":      "package progress\n",
		"lycaon/internal/scan/s.go":          "package scan\n",
		"lycaon/internal/session/store/s.go": "package store\n",
		"lycaon/internal/worker/w.go":        "package worker\n",
		"lycaon/internal/workflow/w.go":      "package workflow\n",
	}
	for name, tc := range map[string]argumentCase{
		"format": {
			"no-sql-string-interpolation", file,
			`package db
import "fmt"
func INPlaceholders() {}
const format = "$" + " %s"
func probe(value string) { fmt.Sprintf(format, value) }
`, "SELECT", "status", 5, nil,
		},
		"named": {
			context, file,
			`package db
import "database/sql"
const q = "SELECT " + "1"
func probe(db *sql.DB) { db.$ }
`, "Query(q)", "QueryContext(nil, q)", 4, nil,
		},
		"runtime": {
			context, file,
			`package db
import "database/sql"
func probe(tx *sql.Tx, q string) { tx.$ }
`, "Exec(q)", "ExecContext(nil, q)", 3, nil,
		},
		"receiver": {
			context, file,
			`package db
import "database/sql"
type index struct{}
func (index) Query(string) {}
func probe(db *sql.DB) { $.Query("SELECT 1") }
`, "db", "index{}", 5, nil,
		},
		"store": {
			store, "internal/call/query.go",
			`package call
import "database/sql"
const query = "SELECT " + "1"
func probe(db *sql.DB, generated string) { db.QueryRowContext(nil, $) }
`, "query", "generated", 4, stores,
		},
		"method expression": {
			store, "internal/call/query.go",
			`package call
import "database/sql"
const query = "SELECT 1"
func probe(tx *sql.Tx, generated string) { (*sql.Tx).ExecContext(tx, nil, $) }
`, "query", "generated", 4, stores,
		},
		"read snapshot": {
			"read-snapshots-begin-on-the-readers", "internal/call/read.go",
			`package call
import "database/sql"
import "github.com/lycaon/lycaon/internal/db"
var _ sql.TxOptions
func probe(store db.Handle) { store.BeginTx(nil, $) }
`, "&sql.TxOptions{ReadOnly: true}", "nil", 5, map[string]string{
				"lycaon/internal/db/store.go": `package db
import "database/sql"
type Handle interface { BeginTx(any, *sql.TxOptions) (*sql.Tx, error) }
type Store struct{}
func (Store) BeginTx(any, *sql.TxOptions) (*sql.Tx, error) { return nil, nil }
func BeginReadSnapshot() {}
`,
			},
		},
		"store receiver": {
			store, "internal/call/query.go",
			`package call
import "database/sql"
type index struct{}
func (index) QueryContext(any, string) {}
func probe(db *sql.DB) { $.QueryContext(nil, "SELECT 1") }
`, "db", "index{}", 5, stores,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.checkFamily(t, sqlschema.Family)
		})
	}
}

func TestSchemaWriteSites(t *testing.T) {
	t.Parallel()
	const file = "internal/db/use.go"
	for name, tc := range map[string]argumentCase{
		"DDL": {
			"no-inline-ddl-in-internal-db", file,
			`package db
const statement = "$"
`, "CREATE TABLE things(id INTEGER)", "SELECT id FROM things", 2, map[string]string{
				"lycaon/internal/db/schema.sql": "CREATE TABLE things(id INTEGER);\n",
			},
		},
		"session": {
			"session-delete-has-one-write-path", file,
			`package db
func DeleteSessionTreeOnly() {}
func probe() string { return "$ FROM sessions WHERE id = ?" }
`, "DELETE", "SELECT id", 3, map[string]string{
				"lycaon/internal/db/schema.sql": "CREATE TABLE sessions(id INTEGER);\n",
				"lycaon/pkg/api/a.go":           "package api\n",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key := file
			if name == "session" {
				key += ":probe"
			}
			tc.checkKey(t, sqlschema.Family, key)
		})
	}
}

func TestNoRowsHandling(t *testing.T) {
	t.Parallel()
	const file = "internal/db/query.go"
	const prelude = `package db
import "database/sql"
func IsNoRows(error) bool { return false }
`
	for name, tc := range map[string]argumentCase{
		"return": {
			"production-go-does-not-return-err-no-rows", file,
			prelude + "func probe() error { return $ }\n", "sql.ErrNoRows", "sql.ErrTxDone", 4, nil,
		},
		"compare": {
			"err-no-rows-is-matched-with-errors-is", file,
			prelude + "func probe(err error) bool { return err == $ }\n", "sql.ErrNoRows", "sql.ErrTxDone", 4, nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tc.checkFamily(t, sqlschema.Family)
		})
	}
}
