package graphsql

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/textfile"
)

type textFixture struct {
	fixture
	files        map[string][]byte
	listed       int
	opened       []string
	openExplicit map[string]bool
	omitted      map[string]bool
	openErr      map[string]error
}

func (f *textFixture) SnapshotID() string { return f.ID }

func (f *textFixture) ListTextPaths(context.Context) ([]string, bool, error) {
	f.listed++
	paths := make([]string, 0, len(f.files))
	for p := range f.files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths, len(f.omitted) > 0, nil
}

func (f *textFixture) OpenText(_ context.Context, path string, explicit bool) (relation.TextFile, bool, bool, error) {
	f.opened = append(f.opened, path)
	if f.openExplicit == nil {
		f.openExplicit = map[string]bool{}
	}
	f.openExplicit[path] = explicit
	if err := f.openErr[path]; err != nil {
		return relation.TextFile{}, false, false, err
	}
	if f.omitted[path] {
		return relation.TextFile{}, false, true, nil
	}
	data, ok := f.files[path]
	if !ok || bytes.IndexByte(data, 0) >= 0 {
		return relation.TextFile{}, false, false, nil
	}
	sha := textfile.SHA256(data)
	return relation.TextFile{
		Path:        path,
		FileVersion: sha,
		Pin: relation.SourcePin{
			SourceID:       "disk:/" + path,
			Revision:       "sha256:" + sha,
			SHA256:         sha,
			Representation: "original_encoded_bytes",
			StartByte:      0,
			EndByte:        int64(len(data)),
		},
		Reader: io.NopCloser(bytes.NewReader(data)),
	}, true, false, nil
}

func TestLinesStreamingAndPushdown(t *testing.T) {
	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{ID: "snap1"}},
		files: map[string][]byte{
			"a.txt":   []byte("first line\nsecond line\nthird line"),
			"b.txt":   []byte("alpha\r\nbeta\r\n"),
			"c.empty": []byte(""),
			"d.bin":   []byte("head\x00tail\n"),
			"e.utf8":  []byte("héllo 世界\nNeedleHere\n"),
		},
	}
	m, c := setup(t, tf)

	// 1. Single-file WHERE path = ... opens ONLY that one file, never calls ListTextPaths.
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{Path: "b.txt"}); err != nil {
		t.Fatalf("load lines: %v", err)
	}
	rows, err := c.QueryContext(t.Context(), "SELECT path, line, text, file_version FROM lines WHERE path = 'b.txt'")
	if err != nil {
		t.Fatalf("query single file: %v", err)
	}
	type lineRow struct {
		path    string
		line    int64
		text    string
		version string
	}
	var got []lineRow
	for rows.Next() {
		var r lineRow
		if err := rows.Scan(&r.path, &r.line, &r.text, &r.version); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, r)
	}
	_ = rows.Close()
	m.End()

	wantVer := textfile.SHA256(tf.files["b.txt"])
	want := []lineRow{
		{"b.txt", 1, "alpha", wantVer},
		{"b.txt", 2, "beta", wantVer},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("CRLF lines = %+v, want %+v", got, want)
	}
	if tf.listed != 0 || !slices.Equal(tf.opened, []string{"b.txt"}) {
		t.Fatalf("single-file pushdown listed=%d opened=%v", tf.listed, tf.opened)
	}

	// 2. Unscoped scan with LIMIT stops early and does not open later files.
	tf.opened = nil
	tf.listed = 0
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load lines: %v", err)
	}
	rows, err = c.QueryContext(t.Context(), "SELECT path, line, text FROM lines LIMIT 2")
	if err != nil {
		t.Fatalf("query limit: %v", err)
	}
	var limited []string
	for rows.Next() {
		var p, txt string
		var ln int64
		if err := rows.Scan(&p, &ln, &txt); err != nil {
			t.Fatalf("scan: %v", err)
		}
		limited = append(limited, p+":"+txt)
	}
	_ = rows.Close()
	m.End()
	if !slices.Equal(limited, []string{"a.txt:first line", "a.txt:second line"}) {
		t.Fatalf("limited = %v", limited)
	}
	if !slices.Equal(tf.opened, []string{"a.txt"}) {
		t.Fatalf("LIMIT 2 should open only a.txt, opened %v", tf.opened)
	}

	// 3. WHERE text LIKE '%needle%' matches case-insensitively and skips binary/empty files.
	tf.opened = nil
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load lines: %v", err)
	}
	rows, err = c.QueryContext(t.Context(), "SELECT path, line, text FROM lines WHERE text LIKE '%needle%'")
	if err != nil {
		t.Fatalf("query like: %v", err)
	}
	var matched []string
	for rows.Next() {
		var p, txt string
		var ln int64
		if err := rows.Scan(&p, &ln, &txt); err != nil {
			t.Fatalf("scan: %v", err)
		}
		matched = append(matched, p+":"+txt)
	}
	_ = rows.Close()
	m.End()
	if !slices.Equal(matched, []string{"e.utf8:NeedleHere"}) {
		t.Fatalf("LIKE match = %v, want [e.utf8:NeedleHere]", matched)
	}

	// 4. Line range pushdown on a single file.
	tf.opened = nil
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{Path: "a.txt"}); err != nil {
		t.Fatalf("load lines: %v", err)
	}
	var text2 string
	if err := c.QueryRowContext(t.Context(), "SELECT text FROM lines WHERE path = 'a.txt' AND line = 2").Scan(&text2); err != nil {
		t.Fatalf("line=2: %v", err)
	}
	m.End()
	if text2 != "second line" {
		t.Fatalf("line 2 = %q, want %q", text2, "second line")
	}
}

func TestLazyFilesContentAndDefinitionsBody(t *testing.T) {
	aSrc := "package main\n\nfunc Foo() int { return 1 }\n"
	bSrc := "package main\n\nfunc Bar() int { return 2 }\n"
	aVer := textfile.SHA256([]byte(aSrc))
	bVer := textfile.SHA256([]byte(bSrc))
	fooStart := strings.Index(aSrc, "func Foo")
	fooEnd := fooStart + len("func Foo() int { return 1 }")
	barStart := strings.Index(bSrc, "func Bar")
	barEnd := barStart + len("func Bar() int { return 2 }")

	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{
			ID: "snap1",
			Tables: map[string][][]any{
				"files": {
					{"a.go", "go", aVer, nil},
					{"b.go", "go", bVer, nil},
				},
				"definitions": {
					{"d1", "Foo", "main.Foo", "function", "a.go", int64(3), int64(1), "go", nil, aVer},
					{"d2", "Bar", "main.Bar", "function", "b.go", int64(3), int64(1), "go", nil, bVer},
				},
			},
			DefinitionSpans: map[string]relation.DefinitionSpan{
				"d1": {Path: "a.go", StartByte: fooStart, EndByte: fooEnd, FileVersion: aVer},
				"d2": {Path: "b.go", StartByte: barStart, EndByte: barEnd, FileVersion: bVer},
			},
		}},
		files: map[string][]byte{
			"a.go": []byte(aSrc),
			"b.go": []byte(bSrc),
		},
	}
	m, c := setup(t, tf)

	// 1. Projecting files without content opens ZERO files.
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"files"}, evidence.Scope{}); err != nil {
		t.Fatalf("load files: %v", err)
	}
	var count int
	if err := c.QueryRowContext(t.Context(), "SELECT count(*) FROM files").Scan(&count); err != nil || count != 2 {
		t.Fatalf("count files = %d, %v", count, err)
	}
	m.End()
	if len(tf.opened) != 0 {
		t.Fatalf("omitting files.content opened files: %v", tf.opened)
	}

	// 2. Projecting files.content for one path opens ONLY that file.
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"files"}, evidence.Scope{Path: "a.go"}); err != nil {
		t.Fatalf("load files: %v", err)
	}
	var content sql.NullString
	if err := c.QueryRowContext(t.Context(), "SELECT content FROM files WHERE path = 'a.go'").Scan(&content); err != nil {
		t.Fatalf("select content: %v", err)
	}
	m.End()
	if !content.Valid || content.String != aSrc {
		t.Fatalf("files.content = %q, want %q", content.String, aSrc)
	}
	if !slices.Equal(tf.opened, []string{"a.go"}) {
		t.Fatalf("files.content opened %v, want [a.go]", tf.opened)
	}

	// 3. Projecting definitions without body opens ZERO files and returns file_version.
	tf.opened = nil
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"definitions"}, evidence.Scope{}); err != nil {
		t.Fatalf("load definitions: %v", err)
	}
	var fv string
	if err := c.QueryRowContext(t.Context(), "SELECT file_version FROM definitions WHERE name = 'Foo'").Scan(&fv); err != nil {
		t.Fatalf("select file_version: %v", err)
	}
	m.End()
	if fv != aVer {
		t.Fatalf("definitions.file_version = %q, want %q", fv, aVer)
	}
	if len(tf.opened) != 0 {
		t.Fatalf("omitting definitions.body opened files: %v", tf.opened)
	}

	// 4. Projecting definitions.body for Bar opens ONLY b.go and slices exact span.
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"definitions"}, evidence.Scope{}); err != nil {
		t.Fatalf("load definitions: %v", err)
	}
	var body string
	if err := c.QueryRowContext(t.Context(), "SELECT body FROM definitions WHERE name = 'Bar'").Scan(&body); err != nil {
		t.Fatalf("select body: %v", err)
	}
	m.End()
	if body != "func Bar() int { return 2 }" {
		t.Fatalf("definitions.body = %q", body)
	}
	if !slices.Equal(tf.opened, []string{"b.go"}) {
		t.Fatalf("definitions.body opened %v, want [b.go]", tf.opened)
	}
}

func TestLinesOrderByConsumed(t *testing.T) {
	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{ID: "snap1"}},
		files: map[string][]byte{
			"a.txt": []byte("z\na\nm\n"),
			"b.txt": []byte("y\nb\n"),
		},
	}
	m, c := setup(t, tf)

	planText := func(query string, scope evidence.Scope) string {
		t.Helper()
		m.Begin(t.Context())
		defer m.End()
		if _, err := m.Load(t.Context(), "main", []string{"lines"}, scope); err != nil {
			t.Fatalf("load lines: %v", err)
		}
		rows, err := c.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query)
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			details = append(details, detail)
		}
		return strings.Join(details, "\n")
	}

	if plan := planText("SELECT line, text FROM lines WHERE path = 'a.txt' ORDER BY line", evidence.Scope{Path: "a.txt"}); strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("ORDER BY line on single path should stream without temp B-tree, got:\n%s", plan)
	}
	if plan := planText("SELECT path, line, text FROM lines ORDER BY path, line", evidence.Scope{}); strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("ORDER BY path, line should stream without temp B-tree, got:\n%s", plan)
	}
	if plan := planText("SELECT line, text FROM lines WHERE path = 'a.txt' ORDER BY line DESC", evidence.Scope{Path: "a.txt"}); !strings.Contains(plan, "TEMP B-TREE") {
		t.Fatalf("ORDER BY line DESC must not claim OrderByConsumed, got:\n%s", plan)
	}
}

func TestDefinitionsBodyVersionAndByteOffsetIntegrity(t *testing.T) {
	origSrc := "package main\n\nconst key = \"sk-secret-value-1234567890\"\n\nfunc Target() string {\n\treturn \"ok\"\n}\n\nfunc WithSecret() string {\n\treturn \"sk-secret-inside-1234567890\"\n}\n"
	origVer := textfile.SHA256([]byte(origSrc))
	targetStart := strings.Index(origSrc, "func Target()")
	targetEnd := targetStart + len("func Target() string {\n\treturn \"ok\"\n}")
	secretStart := strings.Index(origSrc, "func WithSecret()")
	secretEnd := secretStart + len("func WithSecret() string {\n\treturn \"sk-secret-inside-1234567890\"\n}")

	cases := []struct {
		name           string
		defID          string
		defName        string
		diskBytes      []byte
		reportedVer    string // if non-empty, simulates a reader returning stale/unredacted FileVersion alongside different bytes
		wantBody       string
		wantIncomplete bool
	}{
		{
			name:           "unchanged",
			defID:          "d1",
			defName:        "Target",
			diskBytes:      []byte(origSrc),
			wantBody:       origSrc[targetStart:targetEnd],
			wantIncomplete: false,
		},
		{
			name:           "changed_between_analysis_and_read",
			defID:          "d1",
			defName:        "Target",
			diskBytes:      []byte("// 30-byte header shift added!\n" + origSrc),
			wantBody:       "",
			wantIncomplete: true,
		},
		{
			name:           "hidden_secret_before_definition",
			defID:          "d1",
			defName:        "Target",
			diskBytes:      []byte(strings.Replace(origSrc, "sk-secret-value-1234567890", "[REDACTED]", 1)),
			reportedVer:    origVer, // even if FileVersion claims origVer, actual bytes shifted!
			wantBody:       "",
			wantIncomplete: true,
		},
		{
			name:           "hidden_secret_inside_definition",
			defID:          "d2",
			defName:        "WithSecret",
			diskBytes:      []byte(strings.Replace(origSrc, "sk-secret-inside-1234567890", "[REDACTED]", 1)),
			reportedVer:    origVer,
			wantBody:       "",
			wantIncomplete: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tf := &textFixture{
				fixture: fixture{Snapshot: relation.Snapshot{
					ID: "snap1",
					Tables: map[string][][]any{
						"definitions": {
							{"d1", "Target", "main.Target", "function", "a.go", int64(5), int64(1), "go", nil, origVer},
							{"d2", "WithSecret", "main.WithSecret", "function", "a.go", int64(9), int64(1), "go", nil, origVer},
						},
					},
					DefinitionSpans: map[string]relation.DefinitionSpan{
						"d1": {Path: "a.go", StartByte: targetStart, EndByte: targetEnd, FileVersion: origVer},
						"d2": {Path: "a.go", StartByte: secretStart, EndByte: secretEnd, FileVersion: origVer},
					},
				}},
				files: map[string][]byte{"a.go": tc.diskBytes},
			}
			var src bound = tf
			if tc.reportedVer != "" {
				src = &versionOverrideTextFixture{textFixture: tf, overrideVer: tc.reportedVer}
			}
			m, c := setup(t, src)
			m.Begin(t.Context())
			if _, err := m.Load(t.Context(), "main", []string{"definitions"}, evidence.Scope{}); err != nil {
				t.Fatalf("load definitions: %v", err)
			}
			var body sql.NullString
			if err := c.QueryRowContext(t.Context(), "SELECT body FROM definitions WHERE name = ?", tc.defName).Scan(&body); err != nil {
				t.Fatalf("query body: %v", err)
			}
			partial := m.LinesPartial()
			m.End()

			if tc.wantBody == "" {
				if body.Valid {
					t.Fatalf("expected omitted (NULL) body, got %q", body.String)
				}
			} else if !body.Valid || body.String != tc.wantBody {
				t.Fatalf("body = (%v, %q), want %q", body.Valid, body.String, tc.wantBody)
			}
			if partial != tc.wantIncomplete {
				t.Fatalf("incomplete = %v, want %v", partial, tc.wantIncomplete)
			}
		})
	}
}

type versionOverrideTextFixture struct {
	*textFixture
	overrideVer string
}

func (f *versionOverrideTextFixture) OpenText(ctx context.Context, path string, explicit bool) (relation.TextFile, bool, bool, error) {
	tf, ok, omitted, err := f.textFixture.OpenText(ctx, path, explicit)
	if ok && f.overrideVer != "" {
		tf.FileVersion = f.overrideVer
	}
	return tf, ok, omitted, err
}

func TestNamedPathsVsJoinWalkExplicitFlag(t *testing.T) {
	aSrc := "alpha\n"
	bSrc := "beta\n"
	aVer := textfile.SHA256([]byte(aSrc))
	bVer := textfile.SHA256([]byte(bSrc))
	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{
			ID: "snap1",
			Tables: map[string][][]any{
				"files": {
					{"a.txt", "text", aVer, nil},
					{"b.txt", "text", bVer, nil},
				},
			},
		}},
		files: map[string][]byte{
			"a.txt": []byte(aSrc),
			"b.txt": []byte(bSrc),
		},
	}
	m, c := setup(t, tf)

	// 1. JOIN without named paths: explicit must be false for every joined path.
	tf.openExplicit = nil
	m.Begin(t.Context())
	m.SetNamedPaths(nil)
	if _, err := m.Load(t.Context(), "main", []string{"files", "lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load join: %v", err)
	}
	rows, err := c.QueryContext(t.Context(), "SELECT l.path, l.text FROM files f JOIN lines l ON l.path = f.path")
	if err != nil {
		t.Fatalf("query join: %v", err)
	}
	for rows.Next() {
	}
	_ = rows.Close()
	m.End()
	if tf.openExplicit["a.txt"] || tf.openExplicit["b.txt"] {
		t.Fatalf("JOIN walk passed explicit=true: %+v", tf.openExplicit)
	}

	// 2. Named paths (path IN ('a.txt', 'b.txt')): explicit must be true for both.
	tf.openExplicit = nil
	m.Begin(t.Context())
	m.SetNamedPaths([]string{"a.txt", "b.txt"})
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load IN: %v", err)
	}
	rows, err = c.QueryContext(t.Context(), "SELECT path, text FROM lines WHERE path IN ('a.txt', 'b.txt')")
	if err != nil {
		t.Fatalf("query IN: %v", err)
	}
	for rows.Next() {
	}
	_ = rows.Close()
	m.End()
	if !tf.openExplicit["a.txt"] || !tf.openExplicit["b.txt"] {
		t.Fatalf("path IN (...) expected explicit=true for both, got %+v", tf.openExplicit)
	}
}

func TestLinesMultiIndexOrAndRepeatedFilterRowids(t *testing.T) {
	makeLines := func(prefix string, n int) []byte {
		var b strings.Builder
		for i := 1; i <= n; i++ {
			fmt.Fprintf(&b, "%s-%d\n", prefix, i)
		}
		return []byte(b.String())
	}
	aBytes := makeLines("a", 15)
	bBytes := makeLines("b", 15)
	cBytes := makeLines("c", 5)

	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{
			ID: "snap1",
			Tables: map[string][][]any{
				"files": {
					{"a.txt", "text", textfile.SHA256(aBytes), nil},
					{"b.txt", "text", textfile.SHA256(bBytes), nil},
					{"c.txt", "text", textfile.SHA256(cBytes), nil},
				},
			},
		}},
		files: map[string][]byte{
			"a.txt": aBytes,
			"b.txt": bBytes,
			"c.txt": cBytes,
		},
	}
	m, c := setup(t, tf)

	explain := func(query string) string {
		t.Helper()
		m.Begin(t.Context())
		defer m.End()
		if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
			t.Fatalf("load lines: %v", err)
		}
		rows, err := c.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query)
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			out = append(out, detail)
		}
		return strings.Join(out, "\n")
	}

	// Cell 1: MULTI-INDEX OR over two files must not lose rows of b.txt.
	orQuery := "SELECT path, line, text FROM lines WHERE (path = 'a.txt' AND line < 5) OR (path = 'b.txt' AND line > 10)"
	if plan := explain(orQuery); !strings.Contains(plan, "MULTI-INDEX OR") {
		t.Fatalf("expected MULTI-INDEX OR plan for %q, got:\n%s", orQuery, plan)
	}
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load lines: %v", err)
	}
	rows, err := c.QueryContext(t.Context(), orQuery)
	if err != nil {
		t.Fatalf("query MULTI-INDEX OR: %v", err)
	}
	var got []string
	for rows.Next() {
		var p, txt string
		var ln int64
		if err := rows.Scan(&p, &ln, &txt); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, fmt.Sprintf("%s:%d:%s", p, ln, txt))
	}
	_ = rows.Close()
	m.End()
	want := []string{
		"a.txt:1:a-1", "a.txt:2:a-2", "a.txt:3:a-3", "a.txt:4:a-4",
		"b.txt:11:b-11", "b.txt:12:b-12", "b.txt:13:b-13", "b.txt:14:b-14", "b.txt:15:b-15",
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("MULTI-INDEX OR rows = %v, want %v", got, want)
	}

	// Cell 2: overlapping MULTI-INDEX OR branches matching the same lines must
	// emit each line once (the b.txt arm prevents SQLite from factoring path='a.txt').
	overlapQuery := "SELECT path, line FROM lines WHERE (path = 'a.txt' AND line <= 5) OR (path = 'a.txt' AND line >= 3 AND line <= 7) OR (path = 'b.txt' AND line = 1)"
	if plan := explain(overlapQuery); !strings.Contains(plan, "MULTI-INDEX OR") {
		t.Fatalf("expected MULTI-INDEX OR plan for %q, got:\n%s", overlapQuery, plan)
	}
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load lines: %v", err)
	}
	rows, err = c.QueryContext(t.Context(), overlapQuery)
	if err != nil {
		t.Fatalf("query overlapping OR: %v", err)
	}
	var overlapRows []string
	for rows.Next() {
		var p string
		var ln int64
		if err := rows.Scan(&p, &ln); err != nil {
			t.Fatalf("scan: %v", err)
		}
		overlapRows = append(overlapRows, fmt.Sprintf("%s:%d", p, ln))
	}
	_ = rows.Close()
	m.End()
	slices.Sort(overlapRows)
	wantOverlap := []string{"a.txt:1", "a.txt:2", "a.txt:3", "a.txt:4", "a.txt:5", "a.txt:6", "a.txt:7", "b.txt:1"}
	if !slices.Equal(overlapRows, wantOverlap) {
		t.Fatalf("overlapping MULTI-INDEX OR rows = %v, want %v", overlapRows, wantOverlap)
	}

	// Cell 3: join that runs the inner side many times gives distinct stable rowids
	// across files and identical rowids when revisiting the same (path, line).
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"files", "lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load join: %v", err)
	}
	rows, err = c.QueryContext(t.Context(), `
		SELECT f.path, l.line, l.rowid
		FROM (SELECT path FROM files UNION ALL SELECT path FROM files) f
		JOIN lines l ON l.path = f.path AND l.line <= 3
	`)
	if err != nil {
		t.Fatalf("query repeated join: %v", err)
	}
	keyToRowid := map[string]int64{}
	rowidToKey := map[int64]string{}
	visits := 0
	for rows.Next() {
		var p string
		var ln, rid int64
		if err := rows.Scan(&p, &ln, &rid); err != nil {
			t.Fatalf("scan: %v", err)
		}
		visits++
		k := fmt.Sprintf("%s:%d", p, ln)
		if prev, ok := keyToRowid[k]; ok && prev != rid {
			t.Fatalf("revisiting %s changed rowid from %d to %d", k, prev, rid)
		}
		if prev, ok := rowidToKey[rid]; ok && prev != k {
			t.Fatalf("rowid %d collided between %s and %s", rid, prev, k)
		}
		keyToRowid[k] = rid
		rowidToKey[rid] = k
	}
	_ = rows.Close()
	m.End()
	if visits != 18 || len(keyToRowid) != 9 {
		t.Fatalf("repeated join visits=%d unique=%d, want visits=18 unique=9", visits, len(keyToRowid))
	}
}

func TestLinesCompactSpansAllocatedBytesPerLine(t *testing.T) {
	const (
		numFiles     = 10
		linesPerFile = 2000
		totalLines   = numFiles * linesPerFile
		maxRetainedB = 24.0 // compact int64 slice per file retains ~8-16 B/line, never O(lines) map entries
	)
	files := make(map[string][]byte, numFiles)
	for f := 0; f < numFiles; f++ {
		var b strings.Builder
		b.Grow(linesPerFile * 12)
		for ln := 1; ln <= linesPerFile; ln++ {
			if f == 5 && ln == 1234 {
				b.WriteString("needle-target\n")
			} else {
				fmt.Fprintf(&b, "line-%04d\n", ln)
			}
		}
		files[fmt.Sprintf("dir/file-%02d.txt", f)] = []byte(b.String())
	}
	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{ID: "snap1"}},
		files:   files,
	}
	m, c := setup(t, tf)

	// Warm up SQLite prepared statement cache / connection buffers.
	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("warmup load: %v", err)
	}
	var warmCount int
	if err := c.QueryRowContext(t.Context(), "SELECT count(*) FROM lines WHERE text GLOB '*needle-target*'").Scan(&warmCount); err != nil {
		t.Fatalf("warmup query: %v", err)
	}
	m.End()
	if warmCount != 1 {
		t.Fatalf("warmup count = %d, want 1", warmCount)
	}

	// Measure live heap retained by statementSpans and total allocs per scanned line
	// for a query that scans 20,000 lines and delivers 1 row.
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	m.Begin(t.Context())
	if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load: %v", err)
	}
	var count int
	if err := c.QueryRowContext(t.Context(), "SELECT count(*) FROM lines WHERE text GLOB '*needle-target*'").Scan(&count); err != nil {
		t.Fatalf("query: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}

	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(m)
	m.End()

	var retained int64
	if after.HeapAlloc > before.HeapAlloc {
		retained = int64(after.HeapAlloc - before.HeapAlloc)
	}
	totalAlloc := int64(after.TotalAlloc - before.TotalAlloc)
	retainedPerLine := float64(retained) / float64(totalLines)
	allocPerLine := float64(totalAlloc) / float64(totalLines)
	t.Logf("scanned=%d lines: retained=%.1f B/line (%d B), totalAlloc=%.1f B/line (%d B)",
		totalLines, retainedPerLine, retained, allocPerLine, totalAlloc)
	if retainedPerLine > maxRetainedB {
		t.Fatalf("statement span tracking retained %.1f B/line (totalAlloc=%.1f B/line), want <= %.1f B/line",
			retainedPerLine, allocPerLine, maxRetainedB)
	}
}

func TestLinesFilterTypeAffinity(t *testing.T) {
	var aBuf strings.Builder
	for i := 1; i <= 10; i++ {
		fmt.Fprintf(&aBuf, "line-%d\n", i)
	}
	tf := &textFixture{
		fixture: fixture{Snapshot: relation.Snapshot{ID: "snap1"}},
		files: map[string][]byte{
			"a.txt": []byte(aBuf.String()),
			"123":   []byte("num-1\nnum-2\nnum-3\n"),
		},
	}
	m, c := setup(t, tf)

	query := func(q string, args ...any) []string {
		t.Helper()
		m.Begin(t.Context())
		defer m.End()
		if _, err := m.Load(t.Context(), "main", []string{"lines"}, evidence.Scope{}); err != nil {
			t.Fatalf("load lines: %v", err)
		}
		rows, err := c.QueryContext(t.Context(), q, args...)
		if err != nil {
			t.Fatalf("query %q %v: %v", q, args, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var p, txt string
			var ln int64
			if err := rows.Scan(&p, &ln, &txt); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, fmt.Sprintf("%s:%d:%s", p, ln, txt))
		}
		return out
	}

	// line = '5'
	if got := query("SELECT path, line, text FROM lines WHERE path = 'a.txt' AND line = '5'"); !slices.Equal(got, []string{"a.txt:5:line-5"}) {
		t.Fatalf("line = '5' -> %v, want [a.txt:5:line-5]", got)
	}
	// line = 5.0
	if got := query("SELECT path, line, text FROM lines WHERE path = 'a.txt' AND line = 5.0"); !slices.Equal(got, []string{"a.txt:5:line-5"}) {
		t.Fatalf("line = 5.0 -> %v, want [a.txt:5:line-5]", got)
	}
	// line >= '5'
	wantGE := []string{"a.txt:5:line-5", "a.txt:6:line-6", "a.txt:7:line-7", "a.txt:8:line-8", "a.txt:9:line-9", "a.txt:10:line-10"}
	if got := query("SELECT path, line, text FROM lines WHERE path = 'a.txt' AND line >= '5'"); !slices.Equal(got, wantGE) {
		t.Fatalf("line >= '5' -> %v, want %v", got, wantGE)
	}
	// path = 123 (matches file "123" by TEXT affinity)
	if got := query("SELECT path, line, text FROM lines WHERE path = 123 AND line = 2"); !slices.Equal(got, []string{"123:2:num-2"}) {
		t.Fatalf("path = 123 -> %v, want [123:2:num-2]", got)
	}
	// bound string parameter (as from Python sqlite3)
	if got := query("SELECT path, line, text FROM lines WHERE path = ? AND line = ?", "a.txt", "5"); !slices.Equal(got, []string{"a.txt:5:line-5"}) {
		t.Fatalf("bound string line = ? ('5') -> %v, want [a.txt:5:line-5]", got)
	}
	if got := query("SELECT path, line, text FROM lines WHERE path = ? AND line >= ?", "a.txt", "8"); !slices.Equal(got, []string{"a.txt:8:line-8", "a.txt:9:line-9", "a.txt:10:line-10"}) {
		t.Fatalf("bound string line >= ? ('8') -> %v", got)
	}
	// NULL bounds stay empty
	if got := query("SELECT path, line, text FROM lines WHERE path = NULL"); len(got) != 0 {
		t.Fatalf("path = NULL -> %v, want empty", got)
	}
	if got := query("SELECT path, line, text FROM lines WHERE path = 'a.txt' AND line = NULL"); len(got) != 0 {
		t.Fatalf("line = NULL -> %v, want empty", got)
	}
	if got := query("SELECT path, line, text FROM lines WHERE path = 'a.txt' AND line >= NULL"); len(got) != 0 {
		t.Fatalf("line >= NULL -> %v, want empty", got)
	}
}

func TestCompactLineSpansLookupAndSparseRuns(t *testing.T) {
	spans := newStatementSpans()
	pinLF := relation.SourcePin{SourceID: "disk:/lf.txt", Revision: "sha256:aaa", EndByte: 20}
	pinCRLF := relation.SourcePin{SourceID: "disk:/crlf.txt", Revision: "sha256:bbb", EndByte: 15}

	// Sparse / out-of-order / revisited lines on lf.txt:
	// line 1: "aaa\n" (start 0, len 3, LF -> next 4)
	// line 2: "bbbb\n" (start 4, len 4, LF -> next 9)
	// line 4: "ccccc\n" (start 14, len 5, LF -> end 19, +1=20)
	f := spans.lineFile("main", "lf.txt", pinLF)
	f.record(4, 14, true) // high line first
	f.record(1, 0, true)  // insert before existing run
	f.record(2, 4, true)  // extend earlier run
	f.record(1, 0, true)  // revisit existing line (idempotent)

	if span, ok := spans.lookup("main", "lines", TextRowKey{Path: "lf.txt", HasPath: true, Line: 1, HasLine: true}, "aaa"); !ok || span.StartByte != 0 || span.EndByte != 3 || !span.HasLF {
		t.Fatalf("lookup line 1 = (%+v, %v)", span, ok)
	}
	// Wrong length against known next start must be rejected.
	if _, ok := spans.lookup("main", "lines", TextRowKey{Path: "lf.txt", HasPath: true, Line: 1, HasLine: true}, "aa"); ok {
		t.Fatal("expected length mismatch against next line start to fail")
	}
	if span, ok := spans.lookup("main", "lines", TextRowKey{Path: "lf.txt", HasPath: true, Line: 4, HasLine: true}, "ccccc"); !ok || span.StartByte != 14 || span.EndByte != 19 {
		t.Fatalf("lookup line 4 = (%+v, %v)", span, ok)
	}
	// Missing line 3 returns false.
	if _, ok := spans.lookup("main", "lines", TextRowKey{Path: "lf.txt", HasPath: true, Line: 3, HasLine: true}, "xxxx"); ok {
		t.Fatal("expected unrecorded line 3 lookup to fail")
	}
	// Single-file fallback works when only one file is recorded, fails when two files exist.
	if _, ok := spans.lookup("main", "lines", TextRowKey{Line: 2, HasLine: true}, "bbbb"); !ok {
		t.Fatal("single-file fallback without HasPath should succeed")
	}

	// CRLF file: "alpha\r\n" (start 0, len 5, !hasLF -> next 7), "beta\r\n" (start 7, len 4, !hasLF -> end 11)
	fc := spans.lineFile("main", "crlf.txt", pinCRLF)
	fc.record(1, 0, false)
	fc.record(2, 7, false)
	if span, ok := spans.lookup("main", "lines", TextRowKey{Path: "crlf.txt", HasPath: true, Line: 1, HasLine: true}, "alpha"); !ok || span.StartByte != 0 || span.EndByte != 5 || span.HasLF {
		t.Fatalf("CRLF lookup line 1 = (%+v, %v)", span, ok)
	}
	// Two files now exist, so lookup without HasPath must fail.
	if _, ok := spans.lookup("main", "lines", TextRowKey{Line: 1, HasLine: true}, "alpha"); ok {
		t.Fatal("lookup without HasPath must fail when multiple files recorded")
	}

	// Single-line fallback without HasLine works when exactly 1 line is recorded in that file.
	single := newStatementSpans()
	fs := single.lineFile("main", "one.txt", pinLF)
	fs.record(2, 4, true)
	if span, ok := single.lookup("main", "lines", TextRowKey{}, "bbbb"); !ok || span.Line != 2 || span.StartByte != 4 || span.EndByte != 8 {
		t.Fatalf("single-file single-line fallback = (%+v, %v)", span, ok)
	}
}
