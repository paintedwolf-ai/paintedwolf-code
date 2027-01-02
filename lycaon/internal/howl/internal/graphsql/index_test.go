package graphsql

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

// Drive every indexable pair from the real schema. Populate ordinary SQLite
// directly with the same values so cursor decoding cannot bias the oracle.
func TestIndexMatrix(t *testing.T) {
	ctx := t.Context()
	db, ordinary, err := sqlconn.Open(ctx, &sqlite.Driver{}, ":memory:")
	testutil.FailErr(t, "open", err)
	defer db.Close()
	defer ordinary.Close()
	if _, err := ordinary.ExecContext(ctx, schema.Reference()); err != nil {
		testutil.FailErr(t, "exec context", err)
	}
	f := &fixture{Snapshot: relation.Snapshot{ID: "fixed"}}
	m, virtual := setup(t, f)
	for name, obj := range m.objects {
		if !slices.ContainsFunc(indexedColumns[:], func(k string) bool { return obj.Position(k) >= 0 }) {
			continue
		}
		values := []string{"needle", "NEEDLE", "needle ", "x", "1"}
		rows := make([][]any, len(values))
		for i, value := range values {
			var args []any
			for _, c := range obj.Columns {
				var v any = value
				if c.Type == "INTEGER" {
					v = int64(i % 2)
				} else if name == "packages" && c.Name == "role" {
					v = "requires"
				}
				args = append(args, v)
				rows[i] = append(rows[i], v)
			}
			if _, err := ordinary.ExecContext(ctx, "INSERT INTO "+name+" VALUES(?"+strings.Repeat(",?", len(args)-1)+")", args...); err != nil {
				t.Fatal(name, err)
			}
		}
		f.Tables = map[string][][]any{name: rows}
		for _, k := range indexedColumns {
			if obj.Position(k) < 0 {
				continue
			}
			t.Run(name+"_"+k, func(t *testing.T) {
				m.Begin(ctx)
				defer m.End()
				if _, err := m.Load(ctx, "main", []string{name}, evidence.Scope{}); err != nil {
					testutil.FailErr(t, "load", err)
				}
				read := func(c *sql.Conn, q string, arg any) []int64 {
					t.Helper()
					r, err := c.QueryContext(ctx, q, arg)
					if err != nil {
						t.Fatal(q, err)
					}
					defer r.Close()
					var ids []int64
					for r.Next() {
						var id int64
						if err := r.Scan(&id); err != nil {
							testutil.FailErr(t, "scan", err)
						}
						ids = append(ids, id)
					}
					if err := r.Err(); err != nil {
						testutil.FailErr(t, "drain result rows", err)
					}
					return ids
				}
				base := "SELECT a.rowid FROM " + name + " AS a WHERE a." + k
				for i, tc := range []struct {
					q   string
					arg any
				}{
					{base + "=? LIMIT 1", "x"},
					{base + "=? ORDER BY 1", "x"},
					{base + "=? COLLATE NOCASE ORDER BY 1", "needle"},
					{base + "=? COLLATE RTRIM ORDER BY 1", "needle"},
					{base + "=? ORDER BY 1", 1},
					{base + " IS ? ORDER BY 1", nil},
					{base + " IN (?, 'x') ORDER BY 1", "needle"},
					{fmt.Sprintf("SELECT a.rowid FROM %[1]s a JOIN %[1]s b ON a.%[2]s=b.%[2]s WHERE b.%[2]s=? ORDER BY 1", name, k), "needle"},
					{fmt.Sprintf("SELECT a.rowid FROM %[1]s a WHERE EXISTS (SELECT 1 FROM %[1]s b WHERE a.%[2]s=b.%[2]s AND b.%[2]s=?) ORDER BY 1", name, k), "x"},
				} {
					before := m.Work()
					actual, want := read(virtual, tc.q, tc.arg), read(ordinary, tc.q, tc.arg)
					if !slices.Equal(actual, want) {
						t.Fatalf("%s got %v want %v", tc.q, actual, want)
					}
					after := m.Work()
					if i == 0 && (after.Visited-before.Visited != 1 || after.Indexed-before.Indexed != int64(len(rows))) {
						t.Fatal("first candidate or index not accounted", before, after)
					}
					if i == 1 && (after.Visited-before.Visited != 1 || after.Indexed != before.Indexed) {
						t.Fatal("warm equality rebuilt", before, after)
					}
					if (i == 2 || i == 3) && after.Visited-before.Visited != int64(len(rows)) {
						t.Fatal("nonbinary constraint pushed", before, after)
					}
				}
			})
		}
	}
}
