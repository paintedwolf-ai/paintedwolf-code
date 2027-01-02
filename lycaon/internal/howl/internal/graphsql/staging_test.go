package graphsql

import (
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/evidence"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/textfile"
)

func writableCodeFixture() *textFixture {
	srcA := []byte("package main\n\nfunc alpha() {}\nfunc beta() {}\n")
	shaA := textfile.SHA256(srcA)
	alphaStart := strings.Index(string(srcA), "func alpha() {}")
	alphaEnd := alphaStart + len("func alpha() {}")
	betaStart := strings.Index(string(srcA), "func beta() {}")
	betaEnd := betaStart + len("func beta() {}")

	return &textFixture{
		fixture: fixture{
			Snapshot: relation.Snapshot{
				ID: "snap1",
				Tables: map[string][][]any{
					"files": {
						{"a.go", "go", shaA, nil},
					},
					"definitions": {
						{"def-alpha", "alpha", "main.alpha", "function", "a.go", int64(3), int64(1), "go", nil, shaA},
						{"def-beta", "beta", "main.beta", "function", "a.go", int64(4), int64(1), "go", nil, shaA},
					},
				},
				DefinitionSpans: map[string]relation.DefinitionSpan{
					"def-alpha": {Path: "a.go", StartByte: alphaStart, EndByte: alphaEnd, FileVersion: shaA},
					"def-beta":  {Path: "a.go", StartByte: betaStart, EndByte: betaEnd, FileVersion: shaA},
				},
			},
		},
		files: map[string][]byte{
			"a.go": srcA,
		},
	}
}

func TestLinesStagingUpdateInsertDeleteAndOverlay(t *testing.T) {
	tf := writableCodeFixture()
	m, c := setup(t, tf)
	m.BindWritable("main", admit.DefaultWritableCode())
	ctx := t.Context()

	execStmt := func(form admit.CodeWriteForm, cols []string, sqlText string) error {
		m.Begin(ctx)
		defer m.End()
		if _, err := m.Load(ctx, "main", []string{"lines"}, evidence.Scope{}); err != nil {
			t.Fatalf("load: %v", err)
		}
		colMap := map[string]bool{}
		for _, col := range cols {
			colMap[col] = true
		}
		m.SetStatement(StatementWrite{Form: form, Columns: map[string]map[string]bool{"lines": colMap}})
		m.BeginStatementWrite()
		_, err := c.ExecContext(ctx, sqlText)
		if err != nil {
			m.RollbackStatementWrite()
			return err
		}
		m.CommitStatementWrite()
		return nil
	}

	// UPDATE a single line.
	if err := execStmt(admit.CodeWriteFormUpdate, []string{"text"}, "UPDATE lines SET text = 'func alpha() { return }' WHERE path = 'a.go' AND line = 3"); err != nil {
		t.Fatalf("update line: %v", err)
	}
	if m.StatementRows() != 1 {
		t.Fatalf("StatementRows = %d, want 1", m.StatementRows())
	}

	// INSERT a new line.
	if err := execStmt(admit.CodeWriteFormInsert, []string{"path", "line", "text"}, "INSERT INTO lines(path, line, text) VALUES ('b.go', 1, 'package b')"); err != nil {
		t.Fatalf("insert line: %v", err)
	}
	if m.StatementRows() != 1 {
		t.Fatalf("StatementRows = %d, want 1", m.StatementRows())
	}

	// DELETE an existing line.
	if err := execStmt(admit.CodeWriteFormDelete, nil, "DELETE FROM lines WHERE path = 'a.go' AND line = 2"); err != nil {
		t.Fatalf("delete line: %v", err)
	}
	if m.StatementRows() != 1 {
		t.Fatalf("StatementRows = %d, want 1", m.StatementRows())
	}

	// 0-matched-rows UPDATE reports StatementRows() == 0.
	if err := execStmt(admit.CodeWriteFormUpdate, []string{"text"}, "UPDATE lines SET text = 'none' WHERE path = 'a.go' AND line = 99"); err != nil {
		t.Fatalf("unmatched update: %v", err)
	}
	if m.StatementRows() != 0 {
		t.Fatalf("StatementRows = %d, want 0", m.StatementRows())
	}

	edits := m.StagedEdits()
	if len(edits) != 3 {
		t.Fatalf("StagedEdits len = %d, want 3: %+v", len(edits), edits)
	}
	if edits[0].Op != CodeEditUpdate || edits[0].Path != "a.go" || edits[0].Line != 3 || edits[0].OldText != "func alpha() {}" || edits[0].NewText != "func alpha() { return }" || edits[0].FileVersion == "" {
		t.Errorf("edit[0] = %+v", edits[0])
	}
	if edits[1].Op != CodeEditInsert || edits[1].Path != "b.go" || edits[1].Line != 1 || edits[1].NewText != "package b" {
		t.Errorf("edit[1] = %+v", edits[1])
	}
	if edits[2].Op != CodeEditDelete || edits[2].Path != "a.go" || edits[2].Line != 2 || edits[2].FileVersion == "" {
		t.Errorf("edit[2] = %+v", edits[2])
	}

	// Verify read-your-own-writes overlay: line 2 gone, line 3 updated, b.go:1 visible.
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"lines"}, evidence.Scope{}); err != nil {
		t.Fatalf("load read: %v", err)
	}
	rows, err := c.QueryContext(ctx, "SELECT path, line, text FROM lines ORDER BY path, line")
	if err != nil {
		t.Fatalf("query overlay: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var p, txt string
		var ln int64
		if err := rows.Scan(&p, &ln, &txt); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, p+":"+txt)
	}
	m.End()
	want := []string{
		"a.go:package main",
		"a.go:func alpha() { return }",
		"a.go:func beta() {}",
		"b.go:package b",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("overlay rows = %v, want %v", got, want)
	}
}

func TestDefinitionsAndFilesStagingAndRowValidation(t *testing.T) {
	tf := writableCodeFixture()
	m, c := setup(t, tf)
	m.BindWritable("main", admit.DefaultWritableCode())
	ctx := t.Context()

	// UPDATE definitions SET body.
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"definitions"}, evidence.Scope{}); err != nil {
		t.Fatalf("load defs: %v", err)
	}
	m.SetStatement(StatementWrite{Form: admit.CodeWriteFormUpdate, Columns: map[string]map[string]bool{"definitions": {"body": true}}})
	m.BeginStatementWrite()
	if _, err := c.ExecContext(ctx, "UPDATE definitions SET body = 'func alpha() { _ = 1 }' WHERE id = 'def-alpha'"); err != nil {
		t.Fatalf("update def body: %v", err)
	}
	m.CommitStatementWrite()
	m.End()

	// UPDATE definitions SET name (single target succeeds).
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"definitions"}, evidence.Scope{}); err != nil {
		t.Fatalf("load defs: %v", err)
	}
	m.SetStatement(StatementWrite{Form: admit.CodeWriteFormUpdate, Columns: map[string]map[string]bool{"definitions": {"name": true}}})
	m.BeginStatementWrite()
	if _, err := c.ExecContext(ctx, "UPDATE definitions SET name = 'gamma' WHERE id = 'def-beta'"); err != nil {
		t.Fatalf("update def name: %v", err)
	}
	m.CommitStatementWrite()
	m.End()

	// Broad rename matching >1 definition to the same target name must fail and roll back the statement.
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"definitions"}, evidence.Scope{}); err != nil {
		t.Fatalf("load defs: %v", err)
	}
	m.SetStatement(StatementWrite{Form: admit.CodeWriteFormUpdate, Columns: map[string]map[string]bool{"definitions": {"name": true}}})
	m.BeginStatementWrite()
	_, err := c.ExecContext(ctx, "UPDATE definitions SET name = 'collide' WHERE path = 'a.go'")
	if err == nil {
		t.Fatal("expected broad rename collision error")
	}
	var cw *admit.CodeWriteRefusal
	if !errors.As(m.Failure(), &cw) || cw.Reason != admit.CodeRefusalBroadRename {
		t.Fatalf("broad rename failure = %v, want CodeRefusalBroadRename", m.Failure())
	}
	m.RollbackStatementWrite()
	m.End()

	// Derived column modification caught at row level with row place (path:line, id).
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"definitions"}, evidence.Scope{}); err != nil {
		t.Fatalf("load defs: %v", err)
	}
	m.SetStatement(StatementWrite{Form: admit.CodeWriteFormUpdate, Columns: map[string]map[string]bool{"definitions": {"kind": true}}})
	m.BeginStatementWrite()
	_, err = c.ExecContext(ctx, "UPDATE definitions SET kind = 'method' WHERE id = 'def-alpha'")
	if err == nil {
		t.Fatal("expected derived column refusal")
	}
	cw = nil
	if !errors.As(m.Failure(), &cw) || cw.Reason != admit.CodeRefusalDerivedColumn || cw.ID != "def-alpha" || cw.Path != "a.go" || cw.Line != 3 {
		t.Fatalf("derived column failure = %+v (err=%v)", cw, m.Failure())
	}
	m.RollbackStatementWrite()
	m.End()

	// Files INSERT, UPDATE, DELETE.
	m.Begin(ctx)
	if _, err := m.Load(ctx, "main", []string{"files"}, evidence.Scope{}); err != nil {
		t.Fatalf("load files: %v", err)
	}
	m.SetStatement(StatementWrite{Form: admit.CodeWriteFormInsert, Columns: map[string]map[string]bool{"files": {"path": true, "content": true}}})
	m.BeginStatementWrite()
	if _, err := c.ExecContext(ctx, "INSERT INTO files(path, content) VALUES ('new.go', 'package n\n')"); err != nil {
		t.Fatalf("insert file: %v", err)
	}
	m.CommitStatementWrite()
	m.End()

	edits := m.StagedEdits()
	if len(edits) != 3 {
		t.Fatalf("StagedEdits len = %d, want 3 (body update, rename, file insert): %+v", len(edits), edits)
	}
	if !edits[0].HasSpan || edits[0].ID != "def-alpha" || edits[0].FileVersion == "" {
		t.Errorf("def body edit = %+v", edits[0])
	}
	if edits[1].ID != "def-beta" || edits[1].OldName != "beta" || edits[1].NewName != "gamma" {
		t.Errorf("def rename edit = %+v", edits[1])
	}
	if edits[2].Table != "files" || edits[2].Op != CodeEditInsert || edits[2].Path != "new.go" {
		t.Errorf("file insert edit = %+v", edits[2])
	}
}

func TestSavepointsAndDiscardStaged(t *testing.T) {
	tf := writableCodeFixture()
	m, c := setup(t, tf)
	m.BindWritable("main", admit.DefaultWritableCode())
	ctx := t.Context()

	stageInsert := func(path string, line int, text string) {
		t.Helper()
		m.Begin(ctx)
		defer m.End()
		if _, err := m.Load(ctx, "main", []string{"lines"}, evidence.Scope{}); err != nil {
			t.Fatalf("load: %v", err)
		}
		m.SetStatement(StatementWrite{Form: admit.CodeWriteFormInsert, Columns: map[string]map[string]bool{"lines": {"path": true, "line": true, "text": true}}})
		m.BeginStatementWrite()
		if _, err := c.ExecContext(ctx, "INSERT INTO lines(path, line, text) VALUES (?, ?, ?)", path, line, text); err != nil {
			t.Fatalf("insert: %v", err)
		}
		m.CommitStatementWrite()
	}

	stageInsert("x.go", 1, "one")
	m.PushSavepoint("sp1")
	stageInsert("x.go", 2, "two")
	m.PushSavepoint("sp2")
	stageInsert("x.go", 3, "three")

	if len(m.StagedEdits()) != 3 {
		t.Fatalf("want 3 staged edits, got %d", len(m.StagedEdits()))
	}

	// Rollback to sp2 drops "three", keeps sp2 active.
	m.RollbackSavepoint("sp2")
	if len(m.StagedEdits()) != 2 {
		t.Fatalf("after rollback sp2: want 2, got %d", len(m.StagedEdits()))
	}

	// Rollback to sp1 drops "two" and nested sp2.
	m.RollbackSavepoint("sp1")
	if len(m.StagedEdits()) != 1 || m.StagedEdits()[0].NewText != "one" {
		t.Fatalf("after rollback sp1: got %+v", m.StagedEdits())
	}

	m.ReleaseSavepoint("sp1")
	if len(m.StagedEdits()) != 1 {
		t.Fatalf("after release sp1: want 1, got %d", len(m.StagedEdits()))
	}

	m.DiscardStaged()
	if m.HasStagedEdits() {
		t.Fatal("expected HasStagedEdits() == false after DiscardStaged")
	}
}
