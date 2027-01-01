package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A question about a file gets the unsaved text or else the file, leaves the
// editor's records alone, and needs no database reader beyond the one its
// statement holds.
func TestCurrentFileOnlyReads(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan-current-file.db")
	rootDir := t.TempDir()
	write := func(path, text string) {
		t.Helper()
		testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(rootDir, path), []byte(text), 0o600))
	}
	for _, path := range []string{"unopened.txt", "saved.txt", "unsaved.txt", "deleted.txt"} {
		write(path, "scanned\n")
	}
	write("binary.txt", "\x00\x01\x02\xff")
	testutil.FailErr(t, "folder", os.Mkdir(filepath.Join(rootDir, "folder.txt"), 0o700))

	projects := project.NewSQLRegistry(store)
	proj, err := projects.Create(ctx, project.CreateParams{Name: "current-file", Roots: []project.AttachRootParams{{Path: rootDir}}})
	testutil.FailErr(t, "create project", err)
	root := proj.Roots[0]
	ledger := sourceledger.New(store, t.TempDir(), sourceledger.Timing{})
	editor := editordoc.New(editordoctest.NewStore(store), ledger, ledger.History, projects, documentcore.New)
	for _, path := range []string{"saved.txt", "unsaved.txt", "deleted.txt"} {
		opened, err := editor.Open(ctx, proj, path, root.ID, "", "window", nil)
		testutil.FailErr(t, "open "+path, err)
		if path == "saved.txt" {
			continue
		}
		_, err = editor.ReplaceSnapshot(ctx, opened.ID, proj.ID, editordoc.SnapshotReplacement{
			DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
			Content:         "typed\n", EOL: "lf",
		})
		testutil.FailErr(t, "type in "+path, err)
	}
	// Another program writes one open file and removes another before the
	// editor has noticed.
	write("saved.txt", "written outside\n")
	testutil.FailErr(t, "remove", os.Remove(filepath.Join(rootDir, "deleted.txt")))

	boundary := sandbox.NewBoundary(sandbox.Config{ProjectRootRequired: true, RejectSymlinkEscape: true},
		[]sandbox.ToolProfile{{ID: "coordinator", Tools: map[string]bool{"command": true}}})
	scope, ok, err := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}.scope(ctx, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1", ProjectID: proj.ID, Agent: "coordinator"},
		Source: tools.InvocationSource{
			Roots:               []projectroot.RootRef{{ID: root.ID, Path: root.Path}},
			SourceWorkspaceKind: api.SourceWorkspaceKindProject,
			EditorDocuments:     NewEditorDocumentsAdapter(editor),
		},
	}, root.ID, "")
	testutil.FailErr(t, "read the scan scope", err)
	if !ok {
		t.Fatal("the project's folder has no scan scope")
	}

	served := func(want string) func(string, string, error) bool {
		return func(text, digest string, err error) bool {
			return err == nil && text == want && digest == textfile.StringSHA256(want)
		}
	}
	unreadable := func(_, _ string, err error) bool { return err != nil && !errors.Is(err, fs.ErrNotExist) }
	questions := []struct {
		path string
		want func(text, digest string, err error) bool
	}{
		{"unopened.txt", served("scanned\n")},
		{"saved.txt", served("written outside\n")},
		{"unsaved.txt", served("typed\n")},
		{"deleted.txt", served("typed\n")},
		{"missing.txt", func(_, _ string, err error) bool { return errors.Is(err, fs.ErrNotExist) }},
		{"folder.txt", unreadable},
		{"binary.txt", unreadable},
	}

	before := editorDocumentRows(t, store)
	// Eight statements hold every database reader, so a question that needs
	// another one never returns.
	const readers = 8
	statements := make([]context.Context, readers)
	held := make([]*db.ReadScope, readers)
	for i := range statements {
		statement, scope := db.WithReadScope(ctx)
		t.Cleanup(scope.Close)
		testutil.FailErr(t, "begin statement", db.InReadSnapshot(statement, store, func(tx *sql.Tx) error {
			var one int
			return tx.QueryRowContext(statement, `SELECT 1`).Scan(&one)
		}))
		statements[i], held[i] = statement, scope
	}
	for i, statement := range statements {
		for _, q := range questions {
			if text, digest, err := scope.CurrentFile(statement, q.path); !q.want(text, digest, err) {
				t.Errorf("statement %d, %s: got %q, %q, %v", i, q.path, text, digest, err)
			}
		}
	}
	for _, scope := range held {
		scope.Close()
	}
	if after := editorDocumentRows(t, store); !slices.Equal(after, before) {
		t.Errorf("questions changed the editor's documents to %q, want %q", after, before)
	}
}

func editorDocumentRows(t *testing.T, store db.Handle) []string {
	t.Helper()
	rows, err := store.QueryContext(t.Context(), `SELECT * FROM editor_documents ORDER BY path`)
	testutil.FailErr(t, "list documents", err)
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	testutil.FailErr(t, "document columns", err)
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		into := make([]any, len(columns))
		for i := range values {
			into[i] = &values[i]
		}
		testutil.FailErr(t, "read document", rows.Scan(into...))
		out = append(out, fmt.Sprintf("%q", values))
	}
	testutil.FailErr(t, "documents", rows.Err())
	return out
}
