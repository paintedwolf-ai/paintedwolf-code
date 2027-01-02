package graphsql

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

type fixture struct {
	relation.Snapshot
	bytes int64
	loads int
}

func (f *fixture) Load(_ context.Context, _ []string) (relation.Snapshot, error) {
	f.loads++
	return f.Snapshot, nil
}

// bound is a source that also accounts for its admitted images.
type bound interface {
	relation.Source
	relation.Budget
	charged() int64
	loaded() int
}

func (f *fixture) charged() int64 { return f.bytes }
func (f *fixture) loaded() int    { return f.loads }

func setup(t *testing.T, f bound) (*Module, *sql.Conn) {
	t.Helper()
	d := sqlite.NewPrivateDriver()
	m, err := Register(d)
	if err != nil {
		t.Fatalf("register graph: %v", err)
	}
	if err := m.Bind("main", "root", f, f); err != nil {
		t.Fatalf("bind: %v", err)
	}
	db, c, err := sqlconn.Open(t.Context(), d, ":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		m.Close()
		if f.charged() != 0 {
			t.Errorf("retained %d bytes", f.charged())
		}
		if err := c.Close(); err != nil {
			t.Errorf("close graph: %v", err)
		}
		if err := db.Close(); err != nil {
			t.Errorf("close pool: %v", err)
		}
		if got := d.ReleasePrivateModules(); got != 1 {
			t.Errorf("released %d graph registrations", got)
		}
		if got := d.ReleasePrivateModules(); got != 0 {
			t.Errorf("repeated release freed %d registrations", got)
		}
	})
	objects, err := schema.Objects()
	if err != nil {
		t.Fatalf("schema: %v", err)
	}
	// Record relations belong to the record module, which this package does not register.
	for _, o := range objects {
		if o.Kind == schema.Catalog || o.Kind == schema.Index || o.Kind == schema.Record {
			continue
		}
		if _, err := c.ExecContext(t.Context(), o.PhysicalSQL()); err != nil {
			t.Fatalf("install %s: %v", o.Name, err)
		}
		if o.Kind != schema.Graph {
			continue
		}
		var n int
		if err := c.QueryRowContext(t.Context(), "SELECT count(*) FROM pragma_table_xinfo(?)", o.Name).Scan(&n); err != nil || n != len(o.Columns) {
			t.Fatalf("introspect %s: %d %v", o.Name, n, err)
		}
	}
	if f.loaded() != 0 {
		t.Fatalf("metadata used %d source loads", f.loaded())
	}
	return m, c
}

func TestConstraintParity(t *testing.T) {
	f := &fixture{Snapshot: relation.Snapshot{ID: "a", Tables: map[string][][]any{"files": {
		{"B", "go", "1", nil}, {"b", "go", "2", nil}, {"é", "go", "3", nil}, {"1", "go", "4", nil}, {"a ", "go", "5", nil},
	}}}}
	m, c := setup(t, f)
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"files"}, evidence.Scope{}); err != nil {
		t.Fatalf("load files: %v", err)
	}
	if _, err := c.ExecContext(t.Context(), "CREATE TABLE ordinary AS SELECT rowid AS id,* FROM files"); err != nil {
		t.Fatalf("copy baseline: %v", err)
	}
	for _, test := range []struct {
		filter string
		v      any
		max    int64
	}{
		{"path=?", "b", 1}, {"path=?", "é", 1}, {"path=?", "absent", 0}, {"path=? COLLATE NOCASE", "b", 5},
		{"path=? COLLATE RTRIM", "a", 5}, {"path=?", 1, 5}, {"path=?", nil, 5}, {"path=? OR path='B'", "é", 5},
		{"path=? AND path='b'", "B", 1},
	} {
		var actual, want []int
		for _, q := range []struct {
			prefix string
			dest   *[]int
		}{{"SELECT id FROM ordinary WHERE ", &want}, {"SELECT rowid FROM files WHERE ", &actual}} {
			m.work.Visited = 0
			*q.dest = matchingIDs(t, c, q.prefix+test.filter+" ORDER BY 1", test.v)
		}
		if !reflect.DeepEqual(actual, want) || m.Work().Visited > test.max {
			t.Errorf("%s (%v) got %v want %v visits %d", test.filter, test.v, actual, want, m.Work().Visited)
		}
	}
}
func matchingIDs(t *testing.T, c *sql.Conn, query string, value any) []int {
	t.Helper()
	var ids []int
	rows, err := c.QueryContext(t.Context(), query, value)
	if err != nil {
		t.Fatalf("filter %q: %v", query, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("read: %v", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	return ids
}
func TestScopeAndGeneration(t *testing.T) {
	f := &fixture{Snapshot: relation.Snapshot{ID: "1", Tables: map[string][][]any{"files": {}, "nodes": {}}}}
	m, c := setup(t, f)
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"files"}, evidence.Scope{}); err != nil {
		t.Fatalf("load files: %v", err)
	}
	var n int
	if err := c.QueryRowContext(t.Context(), "SELECT count(*) FROM nodes").Scan(&n); err == nil {
		t.Fatal("extra provider evidence became visible")
	}
	m.End()
	m.Begin(t.Context())
	f.ID = "2"
	if _, err := m.Load(t.Context(), "main", []string{"nodes"}, evidence.Scope{}); err == nil {
		t.Fatal("mixed generations")
	}
	f.ID = "1"
	if _, err := m.Load(t.Context(), "main", []string{"calls"}, evidence.Scope{}); err == nil {
		t.Fatal("missing relation")
	}
}
func (f *fixture) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	f.bytes += n
	return func() { f.bytes -= n }, nil
}

func TestWarmLookup(t *testing.T) {
	f := &fixture{Snapshot: relation.Snapshot{ID: "a", Tables: map[string][][]any{"files": {{"a", "go", "1", nil}, {"b", "go", "2", nil}}}}}
	m, c := setup(t, f)
	for turn := 0; turn < 2; turn++ {
		m.Begin(t.Context())
		if _, err := m.Load(t.Context(), "main", []string{"files"}, evidence.Scope{}); err != nil {
			t.Fatalf("load: %v", err)
		}
		var count int
		if err := c.QueryRowContext(t.Context(), "SELECT count(*) FROM MAIN.files WHERE path='a'").Scan(&count); err != nil || count != 1 {
			t.Fatalf("lookup %d: %v", count, err)
		}
		work := m.Work()
		if f.bytes <= 0 || f.loads != 1 || work.Visited != 1 {
			t.Errorf("lookup turn %d: %+v loads %d bytes %d", turn, work, f.loads, f.bytes)
		}
		if turn == 0 && (work.Validated != 2 || work.Indexed != 2) {
			t.Errorf("cold %+v", work)
		}
		if turn == 1 && (work.Validated != 0 || work.Indexed != 0 || work.Hits != 1) {
			t.Errorf("warm %+v", work)
		}
		m.End()
	}
}

func TestInterruptedEvidenceReadLeavesNoCachedDigest(t *testing.T) {
	t.Parallel()
	f := &fixture{Snapshot: relation.Snapshot{ID: "a", Tables: map[string][][]any{"files": {
		{"a", "go", "1", nil}, {"b", "go", "2", nil},
	}}}}
	m, _ := setup(t, f)
	read := func(interrupt bool) string {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		m.Begin(ctx)
		defer m.End()
		if _, err := m.Load(ctx, "main", []string{"files"}, evidence.Scope{}); err != nil {
			t.Fatalf("load files: %v", err)
		}
		if interrupt {
			cancel()
		}
		value, err := m.EvidenceDigest("main", "files", map[string]bool{"path": true})
		if interrupt {
			if !errors.Is(err, context.Canceled) || value != "" {
				t.Fatalf("interrupted scan = %q, %v", value, err)
			}
		} else if err != nil || value == "" {
			t.Fatalf("completed scan = %q, %v", value, err)
		}
		return value
	}
	read(true)
	read(true)
	if retry, replay := read(false), read(false); retry != replay || f.loads != 1 {
		t.Fatalf("retry %q and replay %q across %d loads", retry, replay, f.loads)
	}
}
