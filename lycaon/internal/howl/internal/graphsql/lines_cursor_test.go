package graphsql

import (
	"bytes"
	"context"
	"database/sql"
	"io"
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
