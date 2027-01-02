package recordsql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

type recorded struct {
	calls map[recordrelations.Name]int
	reqs  map[recordrelations.Name][]recordrelations.Request
}

func fakeFieldString(t *testing.T) func(rel recordrelations.Name, field string) string {
	t.Helper()
	allowed := map[string]map[string]string{}
	for _, list := range [](func() ([]schema.Object, error)){schema.Objects, schema.Records} {
		objects, err := list()
		testutil.FailErr(t, "schema", err)
		for _, o := range objects {
			cols := map[string]string{}
			for _, c := range o.Columns {
				if len(c.Allowed) > 0 {
					cols[goName(c.Name)] = c.Allowed[0]
				}
			}
			if len(cols) > 0 {
				allowed[o.Name] = cols
			}
		}
	}
	return func(rel recordrelations.Name, field string) string {
		if v := allowed[string(rel)][field]; v != "" {
			return v
		}
		return "x"
	}
}

// fakeReaders binds every reader slot. Each returns one row with every
// column set, so a value taken from it is never NULL.
func fakeReaders(t *testing.T, rec *recorded) *recordrelations.Readers {
	t.Helper()
	fieldStr := fakeFieldString(t)
	readers := &recordrelations.Readers{
		FileTextShown: func(context.Context, recordrelations.FileText) error { return nil },
	}
	v := reflect.ValueOf(readers).Elem()
	for _, rel := range catalogRelations(t) {
		field := v.FieldByName(goName(string(rel.Name)))
		if !field.IsValid() {
			t.Fatalf("no reader slot for %s", rel.Name)
		}
		name := rel.Name
		hasFileText := len(rel.FileText) > 0
		rowType := field.Type().Out(0).Elem()
		field.Set(reflect.MakeFunc(field.Type(), func(args []reflect.Value) []reflect.Value {
			rec.calls[name]++
			req := args[1].Interface().(recordrelations.Request)
			rec.reqs[name] = append(rec.reqs[name], req)
			if hasFileText {
				req.ShowsFileText(recordrelations.FileText{RootID: "r1", Path: "a.go", Text: "x"})
			}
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
					target.SetString(fieldStr(name, rowType.Field(i).Name))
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
		for _, q := range rel.Pins() {
			if q.Example != "" {
				if got[q.Column] != q.Example {
					t.Errorf("%s example did not pass %s=%q: %v", rel.Name, q.Column, q.Example, got)
				}
			} else if got[q.Column] != "x" && got[q.Column] != int64(1) {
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
		// A required column that is not an argument is pinned beside them.
		pinned, pins := " WHERE TRUE", 0
		for _, q := range rel.Requires {
			if !slices.Contains(rel.Arguments, q.Column) {
				pinned += " AND " + q.Column + " = 'x'"
				pins++
			}
		}
		query := "SELECT " + strings.Join(rel.Arguments, ", ") + " FROM " + string(rel.Name) + "(" + strings.Join(values, ", ") + ")" + pinned
		got, err := firstRow(ctx, c, query, len(rel.Arguments))
		testutil.FailErr(t, query, err)
		for i, v := range got {
			if v != "x" {
				t.Errorf("%s argument %s read back %v", rel.Name, rel.Arguments[i], v)
			}
		}
		if req := rec.reqs[rel.Name]; len(req) != 1 || len(req[0].Equal) != len(rel.Arguments)+pins {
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
				_, err := drain(ctx, c, "SELECT * FROM "+string(rel.Name)+"("+strings.Join(malformed, ", ")+")"+pinned)
				var refused *recordrelations.FilterRequiredError
				if err == nil || !errors.As(m.Failure(), &refused) || refused.Column != arg {
					t.Errorf("%s(%s=%s): err %v failure %v", rel.Name, arg, bad, err, m.Failure())
				} else if wantWrongType := bad != "NULL"; refused.WrongType != wantWrongType {
					t.Errorf("%s(%s=%s): WrongType=%v, want %v (err=%q)", rel.Name, arg, bad, refused.WrongType, wantWrongType, refused.Error())
				}
				m.End()
			}
		}
		if len(rec.reqs[rel.Name]) != 1 {
			t.Errorf("%s reader ran for a malformed argument", rel.Name)
		}
	}
}

// LIKE and GLOB patterns on a relation's pattern column reach its reader,
// together with the columns the statement reads. SQLite still applies them.
func TestPatternsAndColumnsReachTheReader(t *testing.T) {
	ctx := t.Context()
	var seen []recordrelations.Request
	m, c := openRecordsWithReaders(t, &recordrelations.Readers{
		ObservedFiles: func(_ context.Context, req recordrelations.Request) ([]recordrelations.ObservedFilesRow, []recordrelations.Incomplete, error) {
			seen = append(seen, req)
			return []recordrelations.ObservedFilesRow{{Path: "dist/a.js", Kind: "file"}, {Path: "src/a.go", Kind: "file"}}, nil, nil
		},
	})
	for where, want := range map[string][]recordrelations.Pattern{
		"path LIKE 'dist/%'":                       {{Text: "dist/%"}},
		"path GLOB 'dist/*'":                       {{Text: "dist/*", Glob: true}},
		"path LIKE 'dist/%' AND path GLOB '*.js'":  {{Text: "dist/%"}, {Text: "*.js", Glob: true}},
		"kind LIKE 'file%' AND path = 'dist/a.js'": nil,
		// The reader would not learn which character escapes a wildcard.
		`path LIKE 'dist/a!.%' ESCAPE '!'`: nil,
	} {
		seen = nil
		m.Begin(ctx)
		m.SetReadColumns(map[string]map[string]bool{"observed_files": {"path": true, "kind": true}})
		n, err := drain(ctx, c, "SELECT path FROM observed_files WHERE "+where)
		m.End()
		testutil.FailErr(t, where, err)
		if n != 1 || len(seen) != 1 || len(seen[0].Patterns) != len(want) {
			t.Errorf("%s: %d rows, requests %+v", where, n, seen)
			continue
		}
		for _, pattern := range want {
			if !slices.Contains(seen[0].Patterns, pattern) {
				t.Errorf("%s: patterns %+v, want %+v", where, seen[0].Patterns, want)
			}
		}
		if !seen[0].Reads("kind") || seen[0].Reads("size") {
			t.Errorf("%s: columns %v", where, seen[0].Columns)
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
	if readCacheKey("main", "git_commits", recordrelations.Request{Equal: map[string]any{"parent_count": "1"}}) == readCacheKey("main", "git_commits", recordrelations.Request{Equal: map[string]any{"parent_count": int64(1)}}) {
		t.Fatal("string \"1\" and int64(1) collided in readCacheKey")
	}
	if readCacheKey("main", "git_commits", recordrelations.Request{Equal: map[string]any{"sha": "a subject:b"}}) == readCacheKey("main", "git_commits", recordrelations.Request{Equal: map[string]any{"sha": "a", "subject": "b"}}) {
		t.Fatal("colliding string constraint sets produced equal readCacheKey")
	}
}

// The reader is given a limit only when the first rows it reads are the first
// rows of the answer.
func TestLimitReachesTheReaderOnlyForTheWholeCondition(t *testing.T) {
	newest := []recordrelations.Order{{Column: "commit_time", Desc: true}}
	for _, tc := range []struct {
		query string
		want  *recordrelations.First
	}{
		{"SELECT sha FROM git_commits ORDER BY commit_time DESC LIMIT 5", &recordrelations.First{Count: 5, By: newest}},
		{"SELECT sha FROM git_commits ORDER BY commit_time DESC LIMIT 5 OFFSET 2", &recordrelations.First{Count: 7, By: newest}},
		{"SELECT sha FROM git_commits WHERE root_id = 'x' ORDER BY commit_time DESC, sha LIMIT 1", &recordrelations.First{Count: 1, By: append(slices.Clone(newest), recordrelations.Order{Column: "sha"})}},
		{"SELECT sha FROM git_commits LIMIT 3", &recordrelations.First{Count: 3}},
		{"SELECT sha FROM git_commits ORDER BY commit_time DESC", nil},
		{"SELECT sha FROM git_commits ORDER BY commit_time DESC LIMIT -1", nil},
		{"SELECT sha FROM git_commits WHERE subject LIKE 'x%' ORDER BY commit_time DESC LIMIT 5", nil},
		{"SELECT sha FROM git_commits WHERE commit_time > 'a' LIMIT 5", nil},
		{"SELECT sha FROM git_commits WHERE sha IN ('x', 'y') ORDER BY commit_time DESC LIMIT 5", nil},
		{"SELECT sha FROM git_commits ORDER BY lower(commit_time) DESC LIMIT 5", nil},
		{"SELECT max(commit_time) FROM git_commits LIMIT 1", nil},
		{"SELECT DISTINCT subject FROM git_commits LIMIT 1", nil},
		{"SELECT c.sha FROM git_commits c JOIN git_refs r ON r.sha = c.sha LIMIT 1", nil},
		{"SELECT sha FROM git_commits UNION ALL SELECT sha FROM git_commits WHERE parent_count = 7 LIMIT 1", &recordrelations.First{Count: 1}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
			m, c := openRecords(t, rec)
			m.Begin(t.Context())
			_, err := drain(t.Context(), c, tc.query)
			m.End()
			testutil.FailErr(t, "run", err)
			reqs := rec.reqs[recordrelations.GitCommits]
			if len(reqs) == 0 {
				t.Fatal("the reader was not asked")
			}
			for _, req := range reqs {
				if !reflect.DeepEqual(req.First, tc.want) {
					t.Fatalf("limit given to the reader = %+v, want %+v", req.First, tc.want)
				}
			}
		})
	}
}

func TestReaderLearnsWhichColumnsAreRead(t *testing.T) {
	rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
	m, c := openRecords(t, rec)
	for _, tc := range []struct {
		columns map[string]bool
		reads   bool
	}{
		{nil, true},
		{map[string]bool{"": true}, false},
		{map[string]bool{"seq": true}, false},
		{map[string]bool{"seq": true, "version_path": true}, true},
	} {
		rec.reqs[recordrelations.SourceChanges] = nil
		m.Begin(t.Context())
		m.SetReadColumns(map[string]map[string]bool{"source_changes": tc.columns})
		_, err := drain(t.Context(), c, "SELECT count(*) FROM source_changes")
		m.End()
		testutil.FailErr(t, "count", err)
		reqs := rec.reqs[recordrelations.SourceChanges]
		if len(reqs) != 1 || reqs[0].Reads("version_path") != tc.reads {
			t.Fatalf("columns %v reached the reader as %+v", tc.columns, reqs)
		}
	}
}

// Over generated bounds a statement returns what plain SQLite returns, and the
// bound its reader is told never excludes a row the statement keeps.
func TestLowerBoundsReachTheReader(t *testing.T) {
	var asked recordrelations.Request
	readers := &recordrelations.Readers{Output: func(_ context.Context, req recordrelations.Request) ([]recordrelations.OutputRow, []recordrelations.Incomplete, error) {
		asked = req
		rows := make([]recordrelations.OutputRow, 0, 9)
		for i := range int64(9) {
			rows = append(rows, recordrelations.OutputRow{Seq: i, Epoch: "e", TaskId: "t", Offset: i, EndOffset: i + 1, Text: "x"})
		}
		return rows, nil, nil
	}}
	m, c := openRecordsWithReaders(t, readers)
	m.Begin(t.Context())
	_, err := c.ExecContext(t.Context(), "CREATE TEMP TABLE plain AS SELECT * FROM output")
	testutil.FailErr(t, "copy rows", err)
	m.End()
	count := func(relation, where string) (n int) {
		t.Helper()
		m.Begin(t.Context())
		defer m.End()
		testutil.FailErr(t, where, c.QueryRowContext(t.Context(), "SELECT count(*) FROM "+relation+" WHERE "+where).Scan(&n))
		return n
	}
	for _, column := range []string{"end_offset", `"offset"`} {
		for _, op := range []string{">", ">="} {
			for _, bound := range []string{"-1", "0", "4", "9", "3.5", "'4'", "NULL"} {
				for _, also := range []string{"", " AND end_offset > 2", " AND task_id = 't'"} {
					where := column + " " + op + " " + bound + also
					asked = recordrelations.Request{}
					if got, want := count("output", where), count("temp.plain", where); got != want {
						t.Fatalf("%s: %d rows, want %d", where, got, want)
					}
					for name, above := range asked.Above {
						kept := count("temp.plain", where+fmt.Sprintf(" AND %q <= %d", name, above))
						if kept != 0 {
							t.Fatalf("%s: told %s above %d, which excludes %d kept rows", where, name, above, kept)
						}
					}
					if _, told := asked.Above[strings.Trim(column, `"`)]; !told && (bound == "0" || bound == "4") && also != " AND end_offset > 2" {
						t.Fatalf("%s: the reader was not told its bound: %+v", where, asked)
					}
				}
			}
		}
	}
}

// The reader stops at any limit it is told, so a limit told beside a lower
// bound would lose rows that the statement keeps.
func TestABoundedStatementKeepsItsLimitFromTheReader(t *testing.T) {
	var asked recordrelations.Request
	readers := &recordrelations.Readers{Output: func(_ context.Context, req recordrelations.Request) ([]recordrelations.OutputRow, []recordrelations.Incomplete, error) {
		asked = req
		rows := make([]recordrelations.OutputRow, 0, 9)
		for i := range int64(9) {
			rows = append(rows, recordrelations.OutputRow{Seq: i, Epoch: "e", TaskId: "t", Offset: i, EndOffset: i + 1, Text: "x"})
		}
		if req.First != nil {
			if len(req.First.By) > 0 && req.First.By[0].Desc {
				slices.Reverse(rows)
			}
			rows = rows[:min(req.First.Count, int64(len(rows)))]
		}
		return rows, nil, nil
	}}
	m, c := openRecordsWithReaders(t, readers)
	m.Begin(t.Context())
	_, err := c.ExecContext(t.Context(), "CREATE TEMP TABLE plain AS SELECT * FROM output")
	testutil.FailErr(t, "copy rows", err)
	m.End()
	offsets := func(relation, rest string) (got []int64) {
		t.Helper()
		m.Begin(t.Context())
		defer m.End()
		rows, err := c.QueryContext(t.Context(), `SELECT "offset" FROM `+relation+rest)
		testutil.FailErr(t, rest, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var offset int64
			testutil.FailErr(t, "scan "+rest, rows.Scan(&offset))
			got = append(got, offset)
		}
		testutil.FailErr(t, "read "+rest, rows.Err())
		return got
	}
	for _, where := range []string{"", ` WHERE "offset" > 4`, ` WHERE "offset" >= 4`, ` WHERE "offset" > 2 AND end_offset > 5`, ` WHERE task_id = 't' AND "offset" > 4`} {
		for _, order := range []string{"", ` ORDER BY "offset"`, ` ORDER BY "offset" DESC`} {
			for _, limit := range []string{" LIMIT 3", " LIMIT 3 OFFSET 2", " LIMIT 20"} {
				rest := where + order + limit
				asked = recordrelations.Request{}
				if got, want := offsets("output", rest), offsets("temp.plain", rest); !slices.Equal(got, want) {
					t.Fatalf("%s: rows %v, want %v", rest, got, want)
				}
				if bounded := where != ""; bounded != (len(asked.Above) > 0) || bounded == (asked.First != nil) {
					t.Fatalf("%s: the reader was told %+v", rest, asked)
				}
			}
		}
	}
}

// The module asks the same rule as statement admission, so a read that reaches
// it runs a reader exactly when the session may read the relation.
func TestAReaderRunsOnlyWithinReach(t *testing.T) {
	ctx := t.Context()
	reaches := map[string]*recordrelations.Reach{
		"none":                 {Kinds: map[recordrelations.Kind]bool{}},
		"all":                  {Kinds: recordrelations.AllKinds(), CommandExecution: true, LoopbackProbe: true},
		"without commands":     {Kinds: recordrelations.AllKinds()},
		"records only":         {Kinds: recordrelations.AllKinds(), CommandScope: recordrelations.CommandScopeRecords, RootRelations: []string{"scans"}},
		"a worker":             {Kinds: recordrelations.AllKinds(), Topology: recordrelations.Topology{IsWorker: true, SessionID: "s", WorkerID: "w"}},
		"a tool was left out":  {Kinds: recordrelations.AllKinds(), Withheld: map[recordrelations.Name]bool{recordrelations.Secrets: true, recordrelations.GitRefs: true}},
		"records of the shell": {Kinds: map[recordrelations.Kind]bool{recordrelations.SandboxKind: true}},
	}
	for name, reach := range reaches {
		for _, records := range []bool{false, true} {
			rec := &recorded{calls: map[recordrelations.Name]int{}, reqs: map[recordrelations.Name][]recordrelations.Request{}}
			m, c := openRecords(t, rec)
			m.BindReach("main", reach, records)
			for _, rel := range catalogRelations(t) {
				if rel.Name == recordrelations.Coverage {
					continue
				}
				m.Begin(ctx)
				_, err := drain(ctx, c, "SELECT count(*) FROM "+string(rel.Name)+whereClauseForRequires(t, rel))
				failure := m.Failure()
				m.End()
				allowed, _ := reach.CanReadObject(string(rel.Name), !records)
				var refused *recordrelations.NotAvailableError
				if errors.As(failure, &refused) == allowed || (err == nil) != allowed || (rec.calls[rel.Name] > 0) != allowed {
					t.Errorf("%s, records database %v, %s: %d reads, %v; allowed %v", name, records, rel.Name, rec.calls[rel.Name], err, allowed)
				}
			}
		}
	}
}

func TestTextEqualityWithNonBinaryCollationDefersToSQLite(t *testing.T) {
	var asked []recordrelations.Request
	readers := &recordrelations.Readers{
		SharedFindings: func(_ context.Context, req recordrelations.Request) ([]recordrelations.SharedFindingsRow, []recordrelations.Incomplete, error) {
			asked = append(asked, req)
			return []recordrelations.SharedFindingsRow{
				{FindingId: "f-1", Seq: 1, Summary: "Alpha", Ref: "r1", CreatedAt: "2026-10-01T00:00:00Z"},
				{FindingId: "f-2", Seq: 2, Summary: "Beta", Ref: "r2", CreatedAt: "2026-10-01T00:00:01Z"},
			}, nil, nil
		},
	}
	m, c := openRecordsWithReaders(t, readers)

	// Plain BINARY equality pushes down Equal to the reader.
	m.Begin(t.Context())
	var id string
	testutil.FailErr(t, "binary equality", c.QueryRowContext(t.Context(), `SELECT finding_id FROM shared_findings WHERE summary = 'Alpha'`).Scan(&id))
	m.End()
	if id != "f-1" || len(asked) != 1 || asked[0].Equal["summary"] != "Alpha" {
		t.Fatalf("binary equality: id=%q asked=%+v", id, asked)
	}

	// Non-BINARY collation (NOCASE) must NOT push down Equal; SQLite compares case-insensitively.
	asked = nil
	m.Begin(t.Context())
	testutil.FailErr(t, "nocase equality", c.QueryRowContext(t.Context(), `SELECT finding_id FROM shared_findings WHERE summary = 'alpha' COLLATE NOCASE`).Scan(&id))
	m.End()
	if id != "f-1" || len(asked) != 1 {
		t.Fatalf("nocase equality: id=%q asked=%+v", id, asked)
	}
	if _, pushed := asked[0].Equal["summary"]; pushed {
		t.Fatalf("non-BINARY collation equality was pushed down to reader: %+v", asked[0].Equal)
	}
}

func TestSharedFindingsWorkerContinuationCursorQuery(t *testing.T) {
	var asked recordrelations.Request
	readers := &recordrelations.Readers{
		SharedFindings: func(_ context.Context, req recordrelations.Request) ([]recordrelations.SharedFindingsRow, []recordrelations.Incomplete, error) {
			asked = req
			return []recordrelations.SharedFindingsRow{
				{FindingId: "f-1", Seq: 1, Summary: "first", Ref: "r1", CreatedAt: "2026-10-01T00:00:00Z"},
				{FindingId: "f-2", Seq: 2, Summary: "second", Ref: "r2", CreatedAt: "2026-10-01T00:00:01Z"},
				{FindingId: "f-3", Seq: 3, Summary: "third", Ref: "r3", CreatedAt: "2026-10-01T00:00:02Z"},
			}, nil, nil
		},
	}
	m, c := openRecordsWithReaders(t, readers)
	m.Begin(t.Context())
	defer m.End()
	var findingID, summary string
	var seq int64
	testutil.FailErr(t, "cursor query", c.QueryRowContext(t.Context(),
		`SELECT finding_id, seq, summary FROM shared_findings WHERE seq > 1 ORDER BY seq ASC LIMIT 1`).Scan(&findingID, &seq, &summary))
	if findingID != "f-2" || seq != 2 || summary != "second" {
		t.Fatalf("continuation cursor row = (%q, %d, %q), want (f-2, 2, second)", findingID, seq, summary)
	}
	bound, ok := asked.Above["seq"]
	if !ok || bound != 1 {
		t.Fatalf("continuation cursor lower bound = %d (ok=%v), want > 1", bound, ok)
	}
}
