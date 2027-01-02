package admit

import (
	"errors"
	"strings"
	"testing"

	"modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

func openCodeAdmitPolicy(t *testing.T, readOnly bool) (Policy, *sqlite.Driver, func(), func(string) (*Plan, error)) {
	t.Helper()
	ctx := t.Context()
	drv := sqlite.NewPrivateDriver()
	db, c, err := sqlconn.Open(ctx, drv, ":memory:?_dqs=0&_defensive=1")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := c.ExecContext(ctx, schema.Reference()+"; CREATE TABLE saved_notes(id INTEGER PRIMARY KEY, body TEXT);"); err != nil {
		_ = c.Close()
		_ = db.Close()
		t.Fatalf("schema: %v", err)
	}
	a := Policy{
		ReadOnly:     readOnly,
		Objects:      make(map[string]schema.Object),
		Schemas:      map[string]bool{"main": true, "temp": true, schema.CatalogSchema: true},
		WritableCode: DefaultWritableCode(),
	}
	objects, err := schema.Objects()
	if err != nil {
		_ = c.Close()
		_ = db.Close()
		t.Fatalf("objects: %v", err)
	}
	for _, o := range objects {
		a.Objects[o.Qualified()] = o
	}
	compile := func(q string) (*Plan, error) {
		toks, _, err := sqlconn.Lex(c, q)
		if err != nil {
			t.Fatalf("lex %q: %v", q, err)
		}
		return a.Compile(ctx, c, q, toks)
	}
	cleanup := func() {
		_ = c.Close()
		_ = db.Close()
	}
	return a, drv, cleanup, compile
}

func TestWritableCodeAdmittedForms(t *testing.T) {
	_, _, cleanup, compile := openCodeAdmitPolicy(t, false)
	defer cleanup()

	cases := []struct {
		sql   string
		table string
		form  CodeWriteForm
		cols  []string
	}{
		{"UPDATE lines SET text = 'hello' WHERE path = 'a.go' AND line = 1", "lines", CodeWriteFormUpdate, []string{"text"}},
		{"INSERT INTO lines(path, line, text) VALUES ('a.go', 1, 'hello')", "lines", CodeWriteFormInsert, []string{"path", "line", "text"}},
		{"INSERT INTO lines(path, line, text) SELECT 'a.go', 2, 'world'", "lines", CodeWriteFormInsertSelect, []string{"path", "line", "text"}},
		{"DELETE FROM lines WHERE path = 'a.go' AND line = 1", "lines", CodeWriteFormDelete, nil},
		{"UPDATE definitions SET body = 'func f() {}' WHERE id = 'd1'", "definitions", CodeWriteFormUpdate, []string{"body"}},
		{"UPDATE definitions SET name = 'g' WHERE id = 'd1'", "definitions", CodeWriteFormUpdate, []string{"name"}},
		{"DELETE FROM definitions WHERE id = 'd1'", "definitions", CodeWriteFormDelete, nil},
		{"UPDATE files SET content = 'package a\n' WHERE path = 'a.go'", "files", CodeWriteFormUpdate, []string{"content"}},
		{"INSERT INTO files(path, content) VALUES ('new.go', 'package main\n')", "files", CodeWriteFormInsert, []string{"path", "content"}},
		{"DELETE FROM files WHERE path = 'a.go'", "files", CodeWriteFormDelete, nil},
	}

	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			p, err := compile(tc.sql)
			if err != nil {
				t.Fatalf("expected admit for %q, got error: %v", tc.sql, err)
			}
			if !p.HasCodeWrites() {
				t.Fatalf("expected HasCodeWrites()=true for %q", tc.sql)
			}
			if p.CodeForm != tc.form {
				t.Errorf("CodeForm = %q, want %q", p.CodeForm, tc.form)
			}
			obj := Object{DB: "main", Name: tc.table}
			if !p.CodeWrites[obj] {
				t.Errorf("CodeWrites missing %+v: %+v", obj, p.CodeWrites)
			}
			for _, col := range tc.cols {
				if !p.CodeWriteCols[obj][col] {
					t.Errorf("CodeWriteCols[%+v] missing %q: %+v", obj, col, p.CodeWriteCols[obj])
				}
			}
		})
	}
}

// Every derived graph relation/view in schema.sql must be refused with
// structured CodeWriteRefusal guidance naming the table and writable target
// (for non-metadata relations).
func TestEveryDerivedGraphRelationRefusedWithGuidance(t *testing.T) {
	_, _, cleanup, compile := openCodeAdmitPolicy(t, false)
	defer cleanup()

	writable := DefaultWritableCode()
	metadataOnly := map[string]bool{
		"snapshot": true, "capabilities": true, "coverage": true, "diagnostics": true,
	}

	objects, err := schema.Objects()
	if err != nil {
		t.Fatalf("objects: %v", err)
	}
	for _, o := range objects {
		if o.Kind != schema.Graph && o.Kind != schema.Catalog {
			continue
		}
		if _, isWritable := writable[o.Name]; isWritable {
			continue
		}
		target := o.Qualified()
		q := "DELETE FROM " + target
		t.Run(target, func(t *testing.T) {
			_, err := compile(q)
			var ref *Refusal
			if !errors.As(err, &ref) || ref.CodeWrite == nil {
				t.Fatalf("%q: got err=%v, want *Refusal with CodeWrite", q, err)
			}
			cw := ref.CodeWrite
			if cw.Reason != CodeRefusalDerivedTable {
				t.Errorf("Reason = %q, want %q", cw.Reason, CodeRefusalDerivedTable)
			}
			if cw.Table != o.Name {
				t.Errorf("Table = %q, want %q", cw.Table, o.Name)
			}
			if !strings.Contains(cw.Message, o.Name) {
				t.Errorf("Message %q does not name table %q", cw.Message, o.Name)
			}
			if o.Kind == schema.Graph && !metadataOnly[o.Name] && cw.Target == "" {
				t.Errorf("Message %q has empty writable Target for derived relation %q", cw.Message, o.Name)
			}
		})
	}
}

func TestDerivedColumnsAndForbiddenFormsRefused(t *testing.T) {
	_, _, cleanup, compile := openCodeAdmitPolicy(t, false)
	defer cleanup()

	cases := []struct {
		name       string
		sql        string
		wantReason string
		wantCol    string
		wantSubstr string
	}{
		{"lines.path update", "UPDATE lines SET path = 'b.go' WHERE path = 'a.go'", CodeRefusalDerivedColumn, "path", "lines.text"},
		{"lines.line update", "UPDATE lines SET line = 2 WHERE path = 'a.go'", CodeRefusalDerivedColumn, "line", "lines.text"},
		{"lines.file_version update", "UPDATE lines SET file_version = 'abc' WHERE path = 'a.go'", CodeRefusalDerivedColumn, "file_version", "lines.text"},
		{"lines.file_version insert", "INSERT INTO lines(path, line, text, file_version) VALUES ('a.go', 1, 'x', 'v')", CodeRefusalDerivedColumn, "file_version", "lines.text"},
		{"definitions.kind update", "UPDATE definitions SET kind = 'method' WHERE id = 'd1'", CodeRefusalDerivedColumn, "kind", "definitions.body"},
		{"definitions.line update", "UPDATE definitions SET line = 9 WHERE id = 'd1'", CodeRefusalDerivedColumn, "line", "definitions.body"},
		{"definitions.path update", "UPDATE definitions SET path = 'b.go' WHERE id = 'd1'", CodeRefusalDerivedColumn, "path", "definitions.body"},
		{"definitions.file_version update", "UPDATE definitions SET file_version = 'v' WHERE id = 'd1'", CodeRefusalDerivedColumn, "file_version", "definitions.body"},
		{"definitions insert", "INSERT INTO definitions(id, name, qualified_name, kind, path, line, col, lang) VALUES ('1','f','f','func','a.go',1,1,'go')", CodeRefusalInsertUnsupported, "", "lines"},
		{"definitions combined name+body", "UPDATE definitions SET name = 'g', body = 'func g(){}' WHERE id = 'd1'", CodeRefusalCombinedColumns, "", "one column at a time"},
		{"definitions broad rename no WHERE", "UPDATE definitions SET name = 'g'", CodeRefusalBroadRename, "name", "WHERE"},
		{"files.path update", "UPDATE files SET path = 'b.go' WHERE path = 'a.go'", CodeRefusalDerivedColumn, "path", "files.content"},
		{"files.lang update", "UPDATE files SET lang = 'python' WHERE path = 'a.go'", CodeRefusalDerivedColumn, "lang", "files.content"},
		{"files.digest update", "UPDATE files SET digest = 'deadbeef' WHERE path = 'a.go'", CodeRefusalDerivedColumn, "digest", "files.content"},
		{"files.digest insert", "INSERT INTO files(path, content, digest) VALUES ('a.go', 'x', 'v')", CodeRefusalDerivedColumn, "digest", "files.content"},
		{"conflict REPLACE", "REPLACE INTO lines(path, line, text) VALUES ('a.go', 1, 'x')", CodeRefusalConflictClause, "", "conflict"},
		{"conflict INSERT OR IGNORE", "INSERT OR IGNORE INTO lines(path, line, text) VALUES ('a.go', 1, 'x')", CodeRefusalConflictClause, "", "conflict"},
		{"conflict UPDATE OR ABORT", "UPDATE OR ABORT lines SET text = 'x' WHERE path = 'a.go'", CodeRefusalConflictClause, "", "conflict"},
		{"conflict ON CONFLICT", "INSERT INTO files(path, content) VALUES ('a.go', 'x') ON CONFLICT(path) DO NOTHING", CodeRefusalConflictClause, "", "conflict"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := compile(tc.sql)
			var ref *Refusal
			if !errors.As(err, &ref) || ref.CodeWrite == nil {
				t.Fatalf("%q: got err=%v, want *Refusal with CodeWrite", tc.sql, err)
			}
			cw := ref.CodeWrite
			if cw.Reason != tc.wantReason {
				t.Errorf("Reason = %q, want %q (msg=%q)", cw.Reason, tc.wantReason, cw.Message)
			}
			if tc.wantCol != "" && cw.Column != tc.wantCol {
				t.Errorf("Column = %q, want %q", cw.Column, tc.wantCol)
			}
			if !strings.Contains(cw.Message, tc.wantSubstr) {
				t.Errorf("Message %q does not contain %q", cw.Message, tc.wantSubstr)
			}
		})
	}
}

func TestCodeSchemaProtectedAndTriggersRefused(t *testing.T) {
	a, _, cleanup, compile := openCodeAdmitPolicy(t, false)
	defer cleanup()

	for _, q := range []string{
		"ALTER TABLE lines ADD COLUMN extra TEXT",
		"DROP TABLE lines",
		"DROP TABLE definitions",
		"DROP VIEW dependencies",
		"CREATE INDEX idx_lines ON lines(path)",
		"CREATE TRIGGER tr_lines AFTER UPDATE ON lines BEGIN SELECT 1; END",
	} {
		t.Run(q, func(t *testing.T) {
			_, err := compile(q)
			var ref *Refusal
			if !errors.As(err, &ref) || ref.RequestInvalid == nil || ref.RequestInvalid.Reason != string(recordrelations.ReasonSchemaProtected) {
				t.Fatalf("%q: got err=%v, want schema_protected", q, err)
			}
		})
	}

	// Trigger-originated DML against a writable code table must be refused as schema_protected.
	for _, code := range []sqlite.AuthorizerActionCode{sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete} {
		plan := &Plan{}
		act := Action{Code: code, Database: "main", X: "lines", Origin: "indirect_trigger"}
		ref := a.checkCodeWriteRefusal(plan, act)
		if ref == nil || ref.RequestInvalid == nil || ref.RequestInvalid.Reason != string(recordrelations.ReasonSchemaProtected) || ref.RequestInvalid.Trigger != "indirect_trigger" || plan.HasCodeWrites() {
			t.Fatalf("trigger %v on lines: got %+v plan=%+v", code, ref, plan)
		}
	}
}

func TestCodeWritesRefusedWhenReadOnly(t *testing.T) {
	_, _, cleanup, compile := openCodeAdmitPolicy(t, true)
	defer cleanup()

	for _, q := range []string{
		"UPDATE lines SET text = 'x' WHERE path = 'a.go' AND line = 1",
		"INSERT INTO lines(path, line, text) VALUES ('a.go', 1, 'x')",
		"DELETE FROM lines WHERE path = 'a.go' AND line = 1",
		"UPDATE definitions SET body = 'x' WHERE id = 'd1'",
		"UPDATE definitions SET name = 'g' WHERE id = 'd1'",
		"DELETE FROM definitions WHERE id = 'd1'",
		"UPDATE files SET content = 'x' WHERE path = 'a.go'",
		"INSERT INTO files(path, content) VALUES ('a.go', 'x')",
		"DELETE FROM files WHERE path = 'a.go'",
		"DELETE FROM calls",
	} {
		t.Run(q, func(t *testing.T) {
			_, err := compile(q)
			var ref *Refusal
			if !errors.As(err, &ref) || !ref.ReadOnly {
				t.Fatalf("%q: got err=%v, want ReadOnly refusal", q, err)
			}
		})
	}
}
