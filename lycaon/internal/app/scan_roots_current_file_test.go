package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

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
)

// TestCurrentFileReadsWithoutWritingOrBlockingReaders verifies that
// scanRoots.scope().CurrentFile reads an open document's accepted text inside
// the statement's pinned ReadScope without writing editor_documents, falls back
// to disk for unopened files, and does not deadlock when as many concurrent
// queries as DB readers run simultaneously.
func TestCurrentFileReadsWithoutWritingOrBlockingReaders(t *testing.T) {
	ctx := t.Context()
	store := testdbfixture.Open(t, "scan-current-file.db")
	rootDir := t.TempDir()
	testutil.FailErr(t, "write unopened.txt", os.WriteFile(filepath.Join(rootDir, "unopened.txt"), []byte("from disk\n"), 0o600))
	testutil.FailErr(t, "write open.txt", os.WriteFile(filepath.Join(rootDir, "open.txt"), []byte("base\n"), 0o600))

	projects := project.NewSQLRegistry(store)
	proj, err := projects.Create(ctx, project.CreateParams{
		Name:  "current-file-test",
		Roots: []project.AttachRootParams{{Path: rootDir}},
	})
	testutil.FailErr(t, "create project", err)
	root := proj.Roots[0]

	ledger := sourceledger.New(store, t.TempDir(), sourceledger.Timing{})
	editorSvc := editordoc.New(editordoctest.NewStore(store), ledger, ledger.History, projects, documentcore.New)
	boundary, err := sandbox.NewBoundary(sandbox.Config{ToolProfiles: []sandbox.ToolProfile{{ID: "coordinator", Tools: map[string]bool{"command": true}}}})
	testutil.FailErr(t, "boundary", err)

	roots := scanRoots{projects: projects, host: &toolhost.Runtime{Boundary: boundary}}
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1", ProjectID: proj.ID, Agent: "coordinator"},
		Source: tools.InvocationSource{
			Roots:           []projectroot.RootRef{{ID: root.ID, Path: root.Path}},
			EditorDocuments: NewEditorDocumentsAdapter(editorSvc),
		},
	}
	scope, ok := roots.scope(ctx, tctx, root.ID, "")
	if !ok {
		t.Fatal("scanRoots.scope = false, want true")
	}

	countDocs := func() int {
		t.Helper()
		var n int
		testutil.FailErr(t, "count editor_documents", store.QueryRowContext(ctx, `SELECT COUNT(*) FROM editor_documents`).Scan(&n))
		return n
	}

	// 1. Reading an unopened file returns disk bytes and creates no editor_documents row.
	diskText, diskSHA, err := scope.CurrentFile(ctx, "unopened.txt")
	testutil.FailErr(t, "CurrentFile unopened", err)
	if diskText != "from disk\n" || diskSHA != textfile.SHA256([]byte("from disk\n")) {
		t.Fatalf("unopened = (%q, %q), want disk content", diskText, diskSHA)
	}
	if got := countDocs(); got != 0 {
		t.Fatalf("editor_documents rows after reading unopened file = %d, want 0", got)
	}

	// 2. Open and edit one document, then verify CurrentFile reads its draft
	// without modifying editor_documents.
	opened, err := editorSvc.Open(ctx, proj, "open.txt", root.ID, "", "window", nil)
	testutil.FailErr(t, "open document", err)
	typed, err := editorSvc.ReplaceSnapshot(ctx, opened.ID, proj.ID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: opened.Revision},
		Content:         "unsaved draft\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "edit document", err)
	var openedAtBefore string
	testutil.FailErr(t, "read opened_at", store.QueryRowContext(ctx, `SELECT opened_at FROM editor_documents WHERE id = ?`, typed.ID).Scan(&openedAtBefore))

	draftText, draftSHA, err := scope.CurrentFile(ctx, "open.txt")
	testutil.FailErr(t, "CurrentFile open", err)
	wantDraftSHA, err := typed.DraftSHA256()
	testutil.FailErr(t, "draft sha", err)
	if draftText != "unsaved draft\n" || draftSHA != wantDraftSHA {
		t.Fatalf("open = (%q, %q), want (%q, %q)", draftText, draftSHA, "unsaved draft\n", wantDraftSHA)
	}
	if got := countDocs(); got != 1 {
		t.Fatalf("editor_documents rows after reading open document = %d, want 1", got)
	}
	var openedAtAfter string
	var revAfter int64
	testutil.FailErr(t, "verify row unchanged", store.QueryRowContext(ctx, `SELECT opened_at, revision FROM editor_documents WHERE id = ?`, typed.ID).Scan(&openedAtAfter, &revAfter))
	if openedAtAfter != openedAtBefore || revAfter != typed.Revision {
		t.Fatalf("editor_documents changed: opened_at %q->%q, revision %d->%d", openedAtBefore, openedAtAfter, typed.Revision, revAfter)
	}

	// 3. As many concurrent statements as there are DB readers (8) all pin their
	// own ReadScope reader simultaneously and then call CurrentFile without deadlocking.
	const concurrentReaders = 8
	queryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var ready, done sync.WaitGroup
	ready.Add(concurrentReaders)
	done.Add(concurrentReaders)
	release := make(chan struct{})
	errs := make(chan error, concurrentReaders)
	for i := range concurrentReaders {
		go func(idx int) {
			defer done.Done()
			scopedCtx, readScope := db.WithReadScope(queryCtx)
			defer readScope.Close()
			if err := db.InReadSnapshot(scopedCtx, store, func(tx *sql.Tx) error {
				var one int
				if err := tx.QueryRowContext(scopedCtx, `SELECT 1`).Scan(&one); err != nil {
					return err
				}
				ready.Done()
				select {
				case <-release:
				case <-queryCtx.Done():
					return queryCtx.Err()
				}
				if idx%2 == 0 {
					got, sha, err := scope.CurrentFile(scopedCtx, "open.txt")
					if err != nil {
						return err
					}
					if got != "unsaved draft\n" || sha != wantDraftSHA {
						return os.ErrInvalid
					}
				} else {
					got, sha, err := scope.CurrentFile(scopedCtx, "unopened.txt")
					if err != nil {
						return err
					}
					if got != "from disk\n" || sha != diskSHA {
						return os.ErrInvalid
					}
				}
				return nil
			}); err != nil {
				errs <- err
			}
		}(i)
	}
	ready.Wait()
	close(release)
	done.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent CurrentFile failed or deadlocked: %v", err)
	}
	if got := countDocs(); got != 1 {
		t.Fatalf("editor_documents rows after 8 concurrent queries = %d, want 1", got)
	}
}
