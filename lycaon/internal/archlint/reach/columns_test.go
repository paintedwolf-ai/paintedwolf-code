package reach_test

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/archlint/reach"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReturningStarCountsAsReadingRow(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, body string) {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Dir(p), 0o755))
		testutil.FailErr(t, "write "+rel, os.WriteFile(p, []byte(body), 0o600))
	}
	write("go.mod", "module example.com/returning\n\ngo 1.24\n")
	write("schema.sql", `
CREATE TABLE inserted (id TEXT PRIMARY KEY, payload TEXT);
CREATE TABLE updated (id TEXT PRIMARY KEY, detail TEXT);
CREATE TABLE deleted (id TEXT PRIMARY KEY, reason TEXT);
CREATE TABLE write_only (id TEXT PRIMARY KEY, unread TEXT);
`)
	write("cmd/app/main.go", `package main

func execSQL(string) {}

func main() {
	execSQL("INSERT INTO inserted(id, payload) VALUES ('1', 'p') RETURNING *")
	execSQL("UPDATE updated SET detail = 'd' WHERE id = '1' RETURNING *")
	execSQL("DELETE FROM deleted WHERE id = '1' RETURNING *")
	execSQL("INSERT INTO write_only(id, unread) VALUES ('1', 'u')")
	execSQL("SELECT id FROM write_only")
}
`)

	got, err := reach.Run(reach.Config{
		Dir:      dir,
		Patterns: []string{"./cmd/..."},
		Scope:    []string{"./..."},
		GOOS:     []string{"linux"},
		Report:   regexp.MustCompile(`^example\.com/returning/`),
		Schema:   filepath.Join(dir, "schema.sql"),
	})
	testutil.FailErr(t, "reach.Run failed", err)

	keys := map[string]bool{}
	for _, f := range got {
		keys[f.Kind+" "+f.Key] = true
	}
	for _, read := range []string{
		"write-only-column inserted.payload",
		"write-only-column updated.detail",
		"write-only-column deleted.reason",
		"write-only-table inserted",
		"write-only-table updated",
		"write-only-table deleted",
	} {
		if keys[read] {
			t.Errorf("RETURNING * table/column reported as unread (%s): %v", read, got)
		}
	}
	if !keys["write-only-column write_only.unread"] {
		t.Errorf("expected write-only-column write_only.unread, got %v", got)
	}
}
