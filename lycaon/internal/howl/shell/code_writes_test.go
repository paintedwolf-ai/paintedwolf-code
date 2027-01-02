package shell

import (
	"bytes"
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/graphsql"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/textfile"
)

type codeTextHost struct {
	*testHost
	files    map[string][]byte
	defSpans map[string]relation.DefinitionSpan
	readOnly bool
	reach    *recordrelations.Reach
}

func newCodeTextHost(t *testing.T) *codeTextHost {
	t.Helper()
	src := []byte("package main\n\nfunc alpha() {}\nfunc beta() {}\n")
	sha := textfile.SHA256(src)
	alphaStart := strings.Index(string(src), "func alpha() {}")
	alphaEnd := alphaStart + len("func alpha() {}")
	betaStart := strings.Index(string(src), "func beta() {}")
	betaEnd := betaStart + len("func beta() {}")

	h := graphHost(t)
	h.facts["files"] = [][]any{{"a.go", "go", sha, nil}}
	h.facts["definitions"] = [][]any{
		{"def-alpha", "alpha", "main.alpha", "function", "a.go", int64(3), int64(1), "go", nil, sha},
		{"def-beta", "beta", "main.beta", "function", "a.go", int64(4), int64(1), "go", nil, sha},
	}
	return &codeTextHost{
		testHost: h,
		files:    map[string][]byte{"a.go": src},
		defSpans: map[string]relation.DefinitionSpan{
			"def-alpha": {Path: "a.go", StartByte: alphaStart, EndByte: alphaEnd, FileVersion: sha},
			"def-beta":  {Path: "a.go", StartByte: betaStart, EndByte: betaEnd, FileVersion: sha},
		},
	}
}

func (c *codeTextHost) SnapshotID() string { return "pinned" }

func (c *codeTextHost) ListTextPaths(context.Context) ([]string, bool, error) {
	paths := make([]string, 0, len(c.files))
	for p := range c.files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	return paths, false, nil
}

func (c *codeTextHost) OpenText(_ context.Context, path string, _ bool) (relation.TextFile, bool, bool, error) {
	data, ok := c.files[path]
	if !ok {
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
			EndByte:        int64(len(data)),
		},
		Reader: io.NopCloser(bytes.NewReader(data)),
	}, true, false, nil
}

func (c *codeTextHost) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	snap, err := c.testHost.Load(ctx, names)
	snap.DefinitionSpans = c.defSpans
	return snap, err
}

func (c *codeTextHost) Open(ctx context.Context, op string, ro bool) (*Lease, error) {
	l, err := c.testHost.Open(ctx, op, ro || c.readOnly)
	if err != nil {
		return nil, err
	}
	l.Source = c
	l.Reach = c.reach
	return l, nil
}

func TestCodeWritesDerivedFactRefusalsThroughShell(t *testing.T) {
	h := newCodeTextHost(t)
	var committed []graphsql.CodeEdit
	code := &CodeWriteHost{
		Commit: func(_ context.Context, edits []graphsql.CodeEdit) error {
			committed = append(committed, edits...)
			return nil
		},
	}

	cases := []struct {
		name       string
		sql        string
		wantReason string
		wantSubstr string
	}{
		{"calls delete", "DELETE FROM calls WHERE path = 'a.py'", admit.CodeRefusalDerivedTable, "lines"},
		{"imports update", "UPDATE imports SET module = 'x' WHERE path = 'a.go'", admit.CodeRefusalDerivedTable, "lines"},
		{"refs delete", "DELETE FROM refs WHERE path = 'a.go'", admit.CodeRefusalDerivedTable, "definitions.name"},
		{"definitions.kind update", "UPDATE definitions SET kind = 'method' WHERE id = 'def-alpha'", admit.CodeRefusalDerivedColumn, "definitions.body"},
		{"definitions insert", "INSERT INTO definitions(id, name, qualified_name, kind, path, line, col, lang) VALUES ('1','f','f','func','a.go',1,1,'go')", admit.CodeRefusalInsertUnsupported, "lines"},
		{"definitions combined", "UPDATE definitions SET name = 'g', body = 'func g(){}' WHERE id = 'def-alpha'", admit.CodeRefusalCombinedColumns, "one column at a time"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := Run(t.Context(), Invocation{
				Args:        []string{mainPath, tc.sql},
				Broker:      h,
				Budget:      h,
				OperationID: "refusal-" + tc.name,
				Code:        code,
			})
			if res.Status != 1 || err == nil {
				t.Fatalf("expected failure for %q, got status=%d err=%v", tc.sql, res.Status, err)
			}
			cw, ok := CodeWriteRefusal(err)
			if !ok {
				t.Fatalf("%q: expected CodeWriteRefusal, got kind=%s err=%v", tc.sql, Kind(err), err)
			}
			if cw.Reason != tc.wantReason {
				t.Errorf("Reason = %q, want %q (msg=%q)", cw.Reason, tc.wantReason, cw.Message)
			}
			if !strings.Contains(cw.Message, tc.wantSubstr) {
				t.Errorf("Message %q does not contain %q", cw.Message, tc.wantSubstr)
			}
		})
	}
	if len(committed) != 0 {
		t.Fatalf("refused statements committed %d edits", len(committed))
	}
}

func TestCodeWritesReadOnlyAndAskModeEnforcement(t *testing.T) {
	modes := []struct {
		name  string
		setup func(*codeTextHost) []string
	}{
		{
			name: "cli_readonly_flag",
			setup: func(*codeTextHost) []string {
				return []string{"-readonly", mainPath, "UPDATE lines SET text = 'x' WHERE path = 'a.go' AND line = 1"}
			},
		},
		{
			name: "lease_readonly_ask_mode",
			setup: func(h *codeTextHost) []string {
				h.readOnly = true
				return []string{mainPath, "UPDATE lines SET text = 'x' WHERE path = 'a.go' AND line = 1"}
			},
		},
		{
			name: "records_scoped_readonly",
			setup: func(h *codeTextHost) []string {
				h.reach = &recordrelations.Reach{CommandScope: recordrelations.CommandScopeRecords}
				return []string{mainPath, "INSERT INTO files(path, content) VALUES ('new.go', 'pkg')"}
			},
		},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			h := newCodeTextHost(t)
			// Seed main db file so -readonly open succeeds.
			invoke(t, h.testHost, "seed", 0, "", mainPath, "CREATE TABLE seed(x INT)")
			var committed []graphsql.CodeEdit
			args := tc.setup(h)
			res, err := Run(t.Context(), Invocation{
				Args:        args,
				Broker:      h,
				Budget:      h,
				OperationID: "ro-" + tc.name,
				Code: &CodeWriteHost{
					Commit: func(_ context.Context, edits []graphsql.CodeEdit) error {
						committed = append(committed, edits...)
						return nil
					},
				},
			})
			if res.Status != 1 || Kind(err) != ReadOnly {
				t.Fatalf("got status=%d kind=%s err=%v, want ReadOnly", res.Status, Kind(err), err)
			}
			if len(committed) != 0 {
				t.Fatalf("read-only mode committed %d edits", len(committed))
			}
		})
	}
}

func TestCodeWritesStagingSavepointsRollbackAndUncommitted(t *testing.T) {
	h := newCodeTextHost(t)
	var committed []graphsql.CodeEdit
	code := &CodeWriteHost{
		Commit: func(_ context.Context, edits []graphsql.CodeEdit) error {
			committed = append(committed, edits...)
			return nil
		},
	}

	// Savepoint rollback keeps only pre-savepoint edit.
	sqlScript := `
		BEGIN;
		UPDATE lines SET text = 'func alpha() { return }' WHERE path = 'a.go' AND line = 3;
		SAVEPOINT s1;
		INSERT INTO lines(path, line, text) VALUES ('b.go', 1, 'package b');
		ROLLBACK TO s1;
		RELEASE s1;
		COMMIT;
	`
	res, err := Run(t.Context(), Invocation{
		Args:        []string{mainPath, sqlScript},
		Broker:      h,
		Budget:      h,
		OperationID: "sp-commit",
		Code:        code,
	})
	if res.Status != 0 || err != nil {
		t.Fatalf("savepoint commit failed: status=%d err=%v", res.Status, err)
	}
	if len(committed) != 1 || committed[0].Table != "lines" || committed[0].Op != graphsql.CodeEditUpdate || committed[0].NewText != "func alpha() { return }" {
		t.Fatalf("committed = %+v, want 1 lines update", committed)
	}

	// Explicit ROLLBACK commits nothing.
	committed = nil
	res, err = Run(t.Context(), Invocation{
		Args:        []string{mainPath, "BEGIN; DELETE FROM files WHERE path = 'a.go'; ROLLBACK;"},
		Broker:      h,
		Budget:      h,
		OperationID: "explicit-rollback",
		Code:        code,
	})
	if res.Status != 0 || err != nil {
		t.Fatalf("rollback failed: status=%d err=%v", res.Status, err)
	}
	if len(committed) != 0 {
		t.Fatalf("rollback committed %+v", committed)
	}

	// Uncommitted transaction fails with UncommittedTransaction and commits nothing.
	res, err = Run(t.Context(), Invocation{
		Args:        []string{mainPath, "BEGIN; UPDATE definitions SET body = 'func alpha(){}' WHERE id = 'def-alpha';"},
		Broker:      h,
		Budget:      h,
		OperationID: "uncommitted",
		Code:        code,
	})
	if res.Status != 1 || Kind(err) != UncommittedTransaction {
		t.Fatalf("uncommitted: got status=%d kind=%s err=%v, want UncommittedTransaction", res.Status, Kind(err), err)
	}
	if len(committed) != 0 {
		t.Fatalf("uncommitted committed %+v", committed)
	}
}

func TestCodeWritesUnmatchedZeroRowsReported(t *testing.T) {
	h := newCodeTextHost(t)
	var unmatched []UnmatchedCodeWrite
	var committed []graphsql.CodeEdit
	code := &CodeWriteHost{
		Commit: func(_ context.Context, edits []graphsql.CodeEdit) error {
			committed = append(committed, edits...)
			return nil
		},
		Unmatched: func(_ context.Context, w UnmatchedCodeWrite) {
			unmatched = append(unmatched, w)
		},
	}

	cases := []struct {
		sql   string
		table string
		form  admit.CodeWriteForm
	}{
		{"UPDATE lines SET text = 'x' WHERE 0", "lines", admit.CodeWriteFormUpdate},
		{"DELETE FROM lines WHERE 0", "lines", admit.CodeWriteFormDelete},
		{"INSERT INTO lines(path, line, text) SELECT 'a.go', 1, 'x' WHERE 0", "lines", admit.CodeWriteFormInsertSelect},
		{"UPDATE definitions SET body = 'x' WHERE 0", "definitions", admit.CodeWriteFormUpdate},
		{"DELETE FROM definitions WHERE 0", "definitions", admit.CodeWriteFormDelete},
		{"UPDATE files SET content = 'x' WHERE 0", "files", admit.CodeWriteFormUpdate},
		{"DELETE FROM files WHERE 0", "files", admit.CodeWriteFormDelete},
	}

	for _, tc := range cases {
		t.Run(tc.sql, func(t *testing.T) {
			unmatched = nil
			res, err := Run(t.Context(), Invocation{
				Args:        []string{mainPath, tc.sql},
				Broker:      h,
				Budget:      h,
				OperationID: "unmatched-" + tc.table,
				Code:        code,
			})
			if res.Status != 0 || err != nil {
				t.Fatalf("unmatched %q failed: status=%d err=%v", tc.sql, res.Status, err)
			}
			if len(unmatched) != 1 || unmatched[0].Table != tc.table || unmatched[0].Form != tc.form {
				t.Fatalf("unmatched = %+v, want [{Table:%s Form:%s}]", unmatched, tc.table, tc.form)
			}
		})
	}
	if len(committed) != 0 {
		t.Fatalf("0-row statements committed %+v", committed)
	}
}

func TestCodeWritesRefuseMixedTransactionWithSavedTables(t *testing.T) {
	h := newCodeTextHost(t)
	invoke(t, h.testHost, "seed-saved", 0, "", mainPath, "CREATE TABLE user_notes(x INT)")

	var committed []graphsql.CodeEdit
	code := &CodeWriteHost{
		Commit: func(_ context.Context, edits []graphsql.CodeEdit) error {
			committed = append(committed, edits...)
			return nil
		},
	}

	// Direction A: saved table write first, then code table write.
	res, err := Run(t.Context(), Invocation{
		Args:        []string{mainPath, "BEGIN; INSERT INTO user_notes VALUES (1); UPDATE lines SET text = 'x' WHERE path = 'a.go' AND line = 1; COMMIT;"},
		Broker:      h,
		Budget:      h,
		OperationID: "mix-saved-first",
		Code:        code,
	})
	if res.Status != 1 {
		t.Fatalf("expected failure for saved-then-code mix, got status=%d err=%v", res.Status, err)
	}
	if cw, ok := CodeWriteRefusal(err); !ok || cw.Reason != admit.CodeRefusalMixedTransaction {
		t.Fatalf("saved-then-code: got %+v (err=%v), want CodeRefusalMixedTransaction", cw, err)
	}

	// Direction B: code table write first, then saved table write.
	res, err = Run(t.Context(), Invocation{
		Args:        []string{mainPath, "BEGIN; UPDATE lines SET text = 'x' WHERE path = 'a.go' AND line = 1; INSERT INTO user_notes VALUES (2); COMMIT;"},
		Broker:      h,
		Budget:      h,
		OperationID: "mix-code-first",
		Code:        code,
	})
	if res.Status != 1 {
		t.Fatalf("expected failure for code-then-saved mix, got status=%d err=%v", res.Status, err)
	}
	if cw, ok := CodeWriteRefusal(err); !ok || cw.Reason != admit.CodeRefusalMixedTransaction {
		t.Fatalf("code-then-saved: got %+v (err=%v), want CodeRefusalMixedTransaction", cw, err)
	}
	if len(committed) != 0 {
		t.Fatalf("mixed transactions committed %+v", committed)
	}

	// TEMP table alongside code table edit IS allowed.
	res, err = Run(t.Context(), Invocation{
		Args:        []string{mainPath, "BEGIN; CREATE TEMP TABLE scratch(x TEXT); INSERT INTO scratch VALUES ('ok'); UPDATE lines SET text = (SELECT x FROM scratch) WHERE path = 'a.go' AND line = 1; COMMIT;"},
		Broker:      h,
		Budget:      h,
		OperationID: "temp-plus-code",
		Code:        code,
	})
	if res.Status != 0 || err != nil {
		t.Fatalf("temp+code failed: status=%d err=%v", res.Status, err)
	}
	if len(committed) != 1 || committed[0].NewText != "ok" {
		t.Fatalf("temp+code committed = %+v, want 1 edit with NewText='ok'", committed)
	}
}
