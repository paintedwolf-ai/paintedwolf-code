//go:build darwin || linux

package editoradmin

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestOpenEditorDocumentResolvesAHeldOutsideFile(t *testing.T) {
	f := newEditorFixture(t)
	folder, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside fixture", err)
	name := filepath.Join(folder, "notes.txt")
	content := []byte("outside notes\n")
	testutil.FailErr(t, "write outside notes", os.WriteFile(name, content, 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}
	project, err := f.h.ProjectRegistry.Get(t.Context(), f.project.ID)
	testutil.FailErr(t, "read project namespace", err)
	outside := project.Outside.ID
	open := func(request wire.OpenEditorDocumentRequest) *httptest.ResponseRecorder {
		request.ClientID = "window"
		return f.serve(t, http.MethodPost, f.projectPath(""), request)
	}
	expectCode(t, "unheld outside path", open(wire.OpenEditorDocumentRequest{RootID: outside, Path: rel}), wire.ApiErrorCodeSourcePathDenied)
	expectCode(t, "unknown file identity", open(wire.OpenEditorDocumentRequest{FileID: uuid.NewString()}), wire.ApiErrorCodeEditorDocumentNotFound)

	const chatID = "outside-chat"
	testdbseed.InsertSession(t, f.h.SourceLedger.LedgerDB(), chatID, project.ID)
	file, err := f.h.SourceLedger.TrackChatFile(t.Context(), sourceledger.TrackInput{
		ProjectID: project.ID, RootID: outside, Path: rel, Content: content,
	}, chatID, sourceledger.ChatFileOpened)
	testutil.FailErr(t, "track opened outside file", err)
	request := wire.OpenEditorDocumentRequest{FileID: file.FileID}
	doc := decodeStatus[wire.EditorDocument](t, "open held identity", open(request), http.StatusCreated)
	if doc.FileID != file.FileID || doc.RootID != outside || doc.Path != rel || doc.BaseSHA256 != fmt.Sprintf("%x", sha256.Sum256(content)) {
		t.Fatalf("editor opened an unexpected file: %+v", doc)
	}
	_, err = f.h.SourceLedger.LedgerDB().ExecContext(t.Context(), "DELETE FROM sessions WHERE id=?", chatID)
	testutil.FailErr(t, "delete the chat", err)
	reopened := decodeStatus[wire.EditorDocument](t, "reopen by retained document", open(request), http.StatusCreated)
	if reopened.ID != doc.ID || reopened.FileID != file.FileID {
		t.Fatalf("reopened editor changed file identity: %+v", reopened)
	}
	testutil.FailErr(t, "move the held folder", os.Rename(folder, folder+"-old"))
	t.Cleanup(func() { testutil.FailErr(t, "remove the moved folder", os.RemoveAll(folder+"-old")) })
	testutil.FailErr(t, "create replacement folder", os.Mkdir(folder, 0o700))
	testutil.FailErr(t, "create replacement file", os.WriteFile(name, []byte("different file"), 0o600))
	expectCode(t, "reopen with replaced parent", open(request), wire.ApiErrorCodeSourcePathDenied)
}

func TestOpenEditorDocumentPassesBaseAttachedRootsToOnDocumentOpened(t *testing.T) {
	f := newEditorFixture(t)
	var observed []*project.Project
	f.h.OnDocumentOpened = func(_ context.Context, p *project.Project) {
		observed = append(observed, p)
	}

	folder, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside fixture", err)
	name := filepath.Join(folder, "notes.txt")
	content := []byte("outside notes\n")
	testutil.FailErr(t, "write outside notes", os.WriteFile(name, content, 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}

	base, err := f.h.ProjectRegistry.Get(t.Context(), f.project.ID)
	testutil.FailErr(t, "read base project", err)
	outside := base.Outside.ID

	const chatID = "outside-base-roots-chat"
	testdbseed.InsertSession(t, f.h.SourceLedger.LedgerDB(), chatID, base.ID)
	file, err := f.h.SourceLedger.TrackChatFile(t.Context(), sourceledger.TrackInput{
		ProjectID: base.ID, RootID: outside, Path: rel, Content: content,
	}, chatID, sourceledger.ChatFileOpened)
	testutil.FailErr(t, "track opened outside file", err)

	// 201 path opening an outside-read projection must still invoke OnDocumentOpened
	// with the base registry project's attached roots (not the outside projection).
	doc := decodeStatus[wire.EditorDocument](t, "open outside file", f.serve(t, http.MethodPost, f.projectPath(""), wire.OpenEditorDocumentRequest{
		FileID: file.FileID, ClientID: "window",
	}), http.StatusCreated)
	if doc.RootID != outside {
		t.Fatalf("opened document root = %q, want outside %q", doc.RootID, outside)
	}
	if len(observed) != 1 {
		t.Fatalf("OnDocumentOpened called %d times after 201 open, want 1", len(observed))
	}
	if got := observed[0]; got == nil || got.ID != base.ID || len(got.Roots) != 1 || got.Roots[0].ID != base.Roots[0].ID || filepath.Clean(got.Roots[0].Path) != filepath.Clean(base.Roots[0].Path) {
		t.Fatalf("201 OnDocumentOpened received %+v, want base attached root %+v", got, base.Roots)
	}

	// 200-by-ID reopen must likewise invoke OnDocumentOpened with the base attached roots.
	decodeStatus[wire.EditorDocument](t, "reopen by document ID", f.serve(t, http.MethodPost, f.projectPath(""), wire.OpenEditorDocumentRequest{
		DocumentID: doc.ID, ClientID: "window",
	}), http.StatusOK)
	if len(observed) != 2 {
		t.Fatalf("OnDocumentOpened called %d times after 200 reopen, want 2", len(observed))
	}
	if got := observed[1]; got == nil || got.ID != base.ID || len(got.Roots) != 1 || got.Roots[0].ID != base.Roots[0].ID || filepath.Clean(got.Roots[0].Path) != filepath.Clean(base.Roots[0].Path) {
		t.Fatalf("200 OnDocumentOpened received %+v, want base attached root %+v", got, base.Roots)
	}
}
