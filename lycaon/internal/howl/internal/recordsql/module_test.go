package recordsql

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"modernc.org/sqlite"
)

type recorded struct {
	calls map[recordrelations.Name]int
	reqs  map[recordrelations.Name][]recordrelations.Request
}

// fakeReaders binds every reader slot. Each returns one row with every
// column set, so a value taken from it is never NULL.
func fakeReaders(t *testing.T, rec *recorded) *recordrelations.Readers {
	t.Helper()
	readers := &recordrelations.Readers{}
	v := reflect.ValueOf(readers).Elem()
	for _, rel := range catalogRelations(t) {
		field := v.FieldByName(goName(string(rel.Name)))
		if !field.IsValid() {
			t.Fatalf("no reader slot for %s", rel.Name)
		}
		name := rel.Name
		rowType := field.Type().Out(0).Elem()
		field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
			rec.calls[name]++
			rec.reqs[name] = append(rec.reqs[name], args[1].Interface().(recordrelations.Request))
			row := reflect.New(rowType).Elem()
			for i := range row.NumField() {
				f := row.Field(i)
				target := f
				if f.Kind() == reflect.Pointer {
					f.Set(reflect.New(f.Type().Elem()))
					target = f.Elem()
				}
				switch target.Kind() {
				case reflect.String:
					target.SetString("x")
				case reflect.Bool:
					target.SetBool(false)
				default:
					target.SetInt(1)
				}
			}
			rows := reflect.MakeSlice(field.Type().Out(0), 0, 1)
			return []reflect.Value{reflect.Append(rows, row), reflect.Zero(field.Type().Out(1)), reflect.Zero(field.Type().Out(2))}
		}))
	}
	return readers
}

func goName(snake string) string {
	var b strings.Builder
	for _, part := range strings.Split(snake, "_") {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

// openRecords declares every record relation in main, as the records
// database and each root database declare theirs.
func openRecords(t *testing.T, rec *recorded) (*Module, *sql.Conn) {
	t.Helper()
	return openRecordsWithReaders(t, fakeReaders(t, rec))
}

func openRecordsWithReaders(t *testing.T, readers *recordrelations.Readers) (*Module, *sql.Conn) {
	t.Helper()
	ctx := t.Context()
	d := sqlite.NewPrivateDriver()
	m, err := Register(d)
	testutil.FailErr(t, "register", err)
	testutil.FailErr(t, "bind", m.Bind("main", readers))
	db, c, err := sqlconn.Open(ctx, d, ":memory:")
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = c.Close(); _ = db.Close(); d.ReleasePrivateModules() })
	for _, list := range [](func() ([]schema.Object, error)){schema.Objects, schema.Records} {
		objects, err := list()
		testutil.FailErr(t, "objects", err)
		for _, o := range objects {
			if o.Kind == schema.Record {
				_, err := c.ExecContext(ctx, o.PhysicalSQL())
				testutil.FailErr(t, "declare "+o.Name, err)
			}
		}
	}
	return m, c
}

// catalogRelations returns the compiled relation of every catalog entry.
func catalogRelations(t *testing.T) []recordrelations.Relation {
	t.Helper()
	catalog, err := recordrelations.Load()
	testutil.FailErr(t, "load catalog", err)
	var out []recordrelations.Relation
	for _, name := range catalog.Names() {
		rel, ok := recordrelations.Lookup(string(name))
		if !ok {
			t.Fatalf("catalog entry %s has no compiled relation", name)
		}
		out = append(out, rel)
	}
	return out
}

// firstRow scans the first of a query's rows into n values.
func firstRow(ctx context.Context, c *sql.Conn, query string, n int) ([]any, error) {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	got := make([]any, n)
	ptrs := make([]any, n)
	for i := range got {
		ptrs[i] = &got[i]
	}
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New("no row")
	}
	return got, rows.Scan(ptrs...)
}

func drain(ctx context.Context, c *sql.Conn, query string) (int, error) {
	rows, err := c.QueryContext(ctx, query)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		n++
	}
	return n, rows.Err()
}

func TestMetadataCallsNoReader(t *testing.T) {
	rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
	m, c := openRecords(t, rec)
	ctx := t.Context()
	m.Begin(ctx)
	defer m.End()
	for _, rel := range catalogRelations(t) {
		name := string(rel.Name)
		for query, want := range map[string]int{
			"PRAGMA table_info(" + name + ")":                         len(rel.Columns),
			"PRAGMA table_xinfo(" + name + ")":                        len(rel.Columns) + len(rel.Arguments),
			"EXPLAIN QUERY PLAN SELECT * FROM " + name:                -1,
			"SELECT sql FROM sqlite_schema WHERE name='" + name + "'": 1,
		} {
			n, err := drain(ctx, c, query)
			testutil.FailErr(t, query, err)
			if want >= 0 && n != want {
				t.Errorf("%s returned %d rows, want %d", query, n, want)
			}
		}
	}
	if m.Calls != 0 || len(rec.calls) != 0 {
		t.Fatalf("metadata called readers %v", rec.calls)
	}
	// Control: a plain read of a relation that requires nothing calls its reader once.
	if _, err := drain(ctx, c, "SELECT * FROM system_info"); err != nil || rec.calls[recordrelations.SystemInfo] != 1 {
		t.Fatalf("read calls %v err %v", rec.calls, err)
	}
}

func TestRequiredValuesAndHostExamples(t *testing.T) {
	ctx := t.Context()
	checked := 0
	for _, rel := range catalogRelations(t) {
		if len(rel.Requires) == 0 {
			if rel.Example() != "" {
				t.Errorf("%s has an example without a required value", rel.Name)
			}
			continue
		}
		checked++
		rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
		m, c := openRecords(t, rec)
		m.Begin(ctx)
		_, err := drain(ctx, c, "SELECT * FROM "+string(rel.Name))
		var missing *recordrelations.FilterRequiredError
		if err == nil || !errors.As(m.Failure(), &missing) || missing.Relation != rel.Name || missing.Column != rel.Requires[0].Column {
			t.Errorf("%s read without its values: err %v failure %v", rel.Name, err, m.Failure())
		}
		if rec.calls[rel.Name] != 0 {
			t.Errorf("%s reader ran without its values", rel.Name)
		}
		m.End()
		m.Begin(ctx)
		n, err := drain(ctx, c, rel.Example())
		if err != nil || n != 1 || m.Failure() != nil {
			t.Errorf("%s example %q: rows %d err %v failure %v", rel.Name, rel.Example(), n, err, m.Failure())
		}
		if rec.calls[rel.Name] != 1 {
			t.Fatalf("%s example called its reader %d times", rel.Name, rec.calls[rel.Name])
		}
		got := rec.reqs[rel.Name][0].Equal
		for _, q := range rel.Requires {
			if got[q.Column] != "x" && got[q.Column] != int64(1) {
				t.Errorf("%s example did not pass %s: %v", rel.Name, q.Column, got)
			}
		}
		m.End()
	}
	if checked == 0 {
		t.Fatal("no relation requires a value")
	}
}

func TestArgumentsReachTheReaderAndTheRow(t *testing.T) {
	ctx := t.Context()
	for _, rel := range catalogRelations(t) {
		if len(rel.Arguments) == 0 {
			continue
		}
		rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
		m, c := openRecords(t, rec)
		m.Begin(ctx)
		values := make([]string, len(rel.Arguments))
		for i := range values {
			values[i] = "'x'"
		}
		query := "SELECT " + strings.Join(rel.Arguments, ", ") + " FROM " + string(rel.Name) + "(" + strings.Join(values, ", ") + ")"
		got, err := firstRow(ctx, c, query, len(rel.Arguments))
		testutil.FailErr(t, query, err)
		for i, v := range got {
			if v != "x" {
				t.Errorf("%s argument %s read back %v", rel.Name, rel.Arguments[i], v)
			}
		}
		if req := rec.reqs[rel.Name]; len(req) != 1 || len(req[0].Equal) != len(rel.Arguments) {
			t.Errorf("%s reader requests %v", rel.Name, req)
		}
		m.End()
		// Each argument given a value that is not text is refused with that
		// argument as the subject, before any reader runs. Optional arguments
		// (not in Requires) accept NULL.
		reqCols := map[string]bool{}
		for _, q := range rel.Requires {
			reqCols[q.Column] = true
		}
		for i, arg := range rel.Arguments {
			badValues := []string{"7", "x'00'"}
			if reqCols[arg] {
				badValues = append([]string{"NULL"}, badValues...)
			}
			for _, bad := range badValues {
				malformed := slices.Clone(values)
				malformed[i] = bad
				m.Begin(ctx)
				_, err := drain(ctx, c, "SELECT * FROM "+string(rel.Name)+"("+strings.Join(malformed, ", ")+")")
				var refused *recordrelations.FilterRequiredError
				if err == nil || !errors.As(m.Failure(), &refused) || refused.Column != arg {
					t.Errorf("%s(%s=%s): err %v failure %v", rel.Name, arg, bad, err, m.Failure())
				}
				m.End()
			}
		}
		if len(rec.reqs[rel.Name]) != 1 {
			t.Errorf("%s reader ran for a malformed argument", rel.Name)
		}
	}
}

// Equal constraint sets reuse a single reader call within a statement, while
// unequal filters whose fmt.Sprint strings collide (or whose values differ in
// type) remain isolated so a cached empty result never hides a later match.
func TestReadCacheKeyIsolatesCollidingAndTypedFilters(t *testing.T) {
	ctx := t.Context()
	var seen []recordrelations.Request
	readers := &recordrelations.Readers{
		GitCommits: func(_ context.Context, req recordrelations.Request) ([]recordrelations.GitCommitsRow, []recordrelations.Incomplete, error) {
			seen = append(seen, req)
			if req.Equal["sha"] == "a" && req.Equal["subject"] == "b" {
				return []recordrelations.GitCommitsRow{{Sha: "a", Subject: "b", ParentCount: 1}}, []recordrelations.Incomplete{{Reason: recordrelations.ReasonShallowHistory, Subject: "pair", Count: 1}}, nil
			}
			if pc, ok := req.Equal["parent_count"].(int64); ok && pc == 1 {
				return []recordrelations.GitCommitsRow{{Sha: "int-row", Subject: "typed", ParentCount: 1}}, nil, nil
			}
			return nil, nil, nil
		},
	}

	d := sqlite.NewPrivateDriver()
	m, err := Register(d)
	testutil.FailErr(t, "register", err)
	testutil.FailErr(t, "bind", m.Bind("main", readers))
	db, c, err := sqlconn.Open(ctx, d, ":memory:")
	testutil.FailErr(t, "open", err)
	t.Cleanup(func() { _ = c.Close(); _ = db.Close(); d.ReleasePrivateModules() })
	objects, err := schema.Objects()
	testutil.FailErr(t, "objects", err)
	for _, o := range objects {
		if o.Kind == schema.Record {
			_, err := c.ExecContext(ctx, o.PhysicalSQL())
			testutil.FailErr(t, "declare "+o.Name, err)
		}
	}

	// 1. Colliding string representations in one statement: sha='a subject:b'
	// returns 0 rows first, then (sha='a', subject='b') must still call the
	// reader and return its match.
	seen = nil
	m.Begin(ctx)
	n, err := drain(ctx, c, "SELECT sha FROM git_commits WHERE sha = 'a subject:b' UNION ALL SELECT sha FROM git_commits WHERE sha = 'a' AND subject = 'b'")
	testutil.FailErr(t, "colliding filters", err)
	calls := m.Calls
	m.End()
	if n != 1 || calls != 2 || len(seen) != 2 {
		t.Fatalf("colliding filters: rows=%d calls=%d seen=%+v, want 1 row and 2 distinct reader calls", n, calls, seen)
	}

	// 2. Equal constraint sets (even with reversed predicate order) reuse 1 call.
	seen = nil
	m.Begin(ctx)
	n, err = drain(ctx, c, "SELECT sha FROM git_commits WHERE sha = 'a' AND subject = 'b' UNION ALL SELECT sha FROM git_commits WHERE subject = 'b' AND sha = 'a'")
	testutil.FailErr(t, "equal filters", err)
	calls = m.Calls
	m.End()
	if n != 2 || calls != 1 || len(seen) != 1 {
		t.Fatalf("equal filters: rows=%d calls=%d seen=%+v, want 2 rows and 1 cached reader call", n, calls, seen)
	}

	// 3. Distinct types (TEXT '1' vs INTEGER 1) do not collide in readCacheKey.
	if readCacheKey("main", "git_commits", map[string]any{"parent_count": "1"}) == readCacheKey("main", "git_commits", map[string]any{"parent_count": int64(1)}) {
		t.Fatal("string \"1\" and int64(1) collided in readCacheKey")
	}
	if readCacheKey("main", "git_commits", map[string]any{"sha": "a subject:b"}) == readCacheKey("main", "git_commits", map[string]any{"sha": "a", "subject": "b"}) {
		t.Fatal("colliding string constraint sets produced equal readCacheKey")
	}
}

// A lower bound spares the reader work and never changes what a statement
// returns. "+seq" keeps SQLite from passing the same bound on. However many
// bounds a join asks for, the relation is read twice for its outer side and
// twice for its inner side at most.
func TestALowerBoundOnlySparesWork(t *testing.T) {
	const last = 6
	var requests []recordrelations.Request
	m, c := openRecordsWithReaders(t, &recordrelations.Readers{
		Events: func(_ context.Context, req recordrelations.Request) ([]recordrelations.EventsRow, []recordrelations.Incomplete, error) {
			requests = append(requests, req)
			var rows []recordrelations.EventsRow
			for seq := int64(1); seq <= last; seq++ {
				if req.From == nil || seq >= *req.From {
					rows = append(rows, recordrelations.EventsRow{Seq: seq, Epoch: "e", Kind: "worker_finished"})
				}
			}
			return rows, nil, nil
		},
	})
	run := func(query string) (out []int64) {
		t.Helper()
		requests = nil
		m.Begin(t.Context())
		defer m.End()
		rows, err := c.QueryContext(t.Context(), query)
		testutil.FailErr(t, query, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n int64
			testutil.FailErr(t, "scan "+query, rows.Scan(&n))
			out = append(out, n)
		}
		testutil.FailErr(t, query, rows.Err())
		return out
	}
	for _, condition := range []string{
		"> 3", ">= 3", "> 0", "> 6", "> -9", "> 3.5", ">= 3.5", "> '3'", "> NULL", "> 9223372036854775807",
		"> 2 AND a.seq >= 4", "BETWEEN 2 AND 4", "= 4", "> 4 OR a.seq IN (1, 2)", ">= 2 AND (a.seq > 4 OR a.seq IN (2))",
	} {
		bounded := "SELECT a.seq FROM events a WHERE a.seq " + condition + " ORDER BY 1"
		if got, want := run(bounded), run(strings.ReplaceAll(bounded, "a.seq ", "+a.seq ")); !slices.Equal(got, want) {
			t.Errorf("%s returned %v, want %v", condition, got, want)
		}
	}
	for _, on := range []string{"b.seq > a.seq", "b.seq >= 7 - a.seq"} {
		joined := "SELECT a.seq * 10 + b.seq FROM events a CROSS JOIN events b ON " + on + " ORDER BY 1"
		got := run(joined)
		if len(requests) > 4 {
			t.Errorf("%s read the relation %d times", on, len(requests))
		}
		if want := run(strings.Replace(joined, "ON b.seq", "ON +b.seq", 1)); !slices.Equal(got, want) {
			t.Errorf("%s returned %v, want %v", on, got, want)
		}
	}
	run("SELECT seq FROM events WHERE seq > 4")
	if len(requests) != 1 || requests[0].From == nil || *requests[0].From != 5 {
		t.Errorf("the reader was asked %+v", requests)
	}
}
