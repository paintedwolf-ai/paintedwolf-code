//go:build darwin || linux

package editoradmin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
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
		return f.serve(t, http.MethodPost, f.projectPath("?checkout_target=project"), request)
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
	doc := decodeStatus[wire.EditorDocument](t, "open outside file", f.serve(t, http.MethodPost, f.projectPath("?checkout_target=project"), wire.OpenEditorDocumentRequest{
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

func assertStructuredAPIError(t *testing.T, label string, rec *httptest.ResponseRecorder, wantCode wire.ApiErrorCode) {
	t.Helper()
	if rec.Code != wantCode.HTTPStatus() {
		t.Fatalf("%s: status = %d, want %d (%s)", label, rec.Code, wantCode.HTTPStatus(), rec.Body.String())
	}
	var errResp wire.ErrorResponse
	testutil.FailErr(t, label+" decode error response", json.Unmarshal(rec.Body.Bytes(), &errResp))
	if errResp.Code != wantCode {
		t.Fatalf("%s: code = %q, want %q", label, errResp.Code, wantCode)
	}
	if errResp.Message == "" {
		t.Fatalf("%s: blank error message in %+v", label, errResp)
	}
}

func TestOpenEditorDocumentOutsideErrorContracts(t *testing.T) {
	f := newEditorFixture(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside fixture", err)
	folder := filepath.Join(base, "held")
	testutil.FailErr(t, "create held folder", os.Mkdir(folder, 0o700))
	name := filepath.Join(folder, "notes.txt")
	content := []byte("outside notes\n")
	testutil.FailErr(t, "write outside notes", os.WriteFile(name, content, 0o600))
	rel, ok := projectroot.OutsideRel(name)
	if !ok {
		t.Fatal("fixture lacks an outside address")
	}

	proj, err := f.h.ProjectRegistry.Get(t.Context(), f.project.ID)
	testutil.FailErr(t, "read project", err)
	outside := proj.Outside.ID
	open := func(req wire.OpenEditorDocumentRequest) *httptest.ResponseRecorder {
		req.ClientID = "window"
		return f.serve(t, http.MethodPost, f.projectPath("?checkout_target=project"), req)
	}

	// 1. Legacy/unregistered {root_id: outside, path} without file_id returns structured 403.
	assertStructuredAPIError(t, "unheld outside path", open(wire.OpenEditorDocumentRequest{RootID: outside, Path: rel}), wire.ApiErrorCodeSourcePathDenied)

	const chatID = "outside-error-chat"
	testdbseed.InsertSession(t, f.h.SourceLedger.LedgerDB(), chatID, proj.ID)
	file, err := f.h.SourceLedger.TrackChatFile(t.Context(), sourceledger.TrackInput{
		ProjectID: proj.ID, RootID: outside, Path: rel, Content: content,
	}, chatID, sourceledger.ChatFileOpened)
	testutil.FailErr(t, "track outside file", err)

	locsBefore, err := f.h.SourceLedger.ChatLocations(t.Context(), chatID)
	testutil.FailErr(t, "read initial locations", err)
	if len(locsBefore) != 1 || locsBefore[0].AnchorIdentity == "" {
		t.Fatalf("initial locations = %+v, want 1 with anchor identity", locsBefore)
	}
	originalIdentity := locsBefore[0].AnchorIdentity

	// 2. Permission revoked on outside file returns structured 403 source_path_denied (not 500).
	if os.Geteuid() != 0 {
		testutil.FailErr(t, "revoke file permissions", os.Chmod(name, 0o000))
		t.Cleanup(func() { _ = os.Chmod(name, 0o600) })
		assertStructuredAPIError(t, "revoked permissions", open(wire.OpenEditorDocumentRequest{FileID: file.FileID}), wire.ApiErrorCodeSourcePathDenied)
		testutil.FailErr(t, "restore file permissions", os.Chmod(name, 0o600))
	}

	// 3. Symlink redirect at outside file path returns structured 403 source_path_denied.
	otherTarget := filepath.Join(base, "redirect-target.txt")
	testutil.FailErr(t, "write redirect target", os.WriteFile(otherTarget, []byte("secret\n"), 0o600))
	testutil.FailErr(t, "remove original file", os.Remove(name))
	testutil.FailErr(t, "create symlink redirect", os.Symlink(otherTarget, name))
	assertStructuredAPIError(t, "symlink redirect", open(wire.OpenEditorDocumentRequest{FileID: file.FileID}), wire.ApiErrorCodeSourcePathDenied)

	// 4. File deleted on disk returns structured 404 editor_document_not_found.
	testutil.FailErr(t, "remove symlink", os.Remove(name))
	assertStructuredAPIError(t, "deleted file", open(wire.OpenEditorDocumentRequest{FileID: file.FileID}), wire.ApiErrorCodeEditorDocumentNotFound)

	// 5. Containing directory replaced (AnchorIdentity mismatch) returns 403 and never silently rebinds.
	testutil.FailErr(t, "move held folder", os.Rename(folder, folder+"-old"))
	testutil.FailErr(t, "create replacement folder", os.Mkdir(folder, 0o700))
	testutil.FailErr(t, "write replacement file", os.WriteFile(name, []byte("impostor\n"), 0o600))
	assertStructuredAPIError(t, "replaced directory", open(wire.OpenEditorDocumentRequest{FileID: file.FileID}), wire.ApiErrorCodeSourcePathDenied)

	locsAfter, err := f.h.SourceLedger.ChatLocations(t.Context(), chatID)
	testutil.FailErr(t, "read locations after directory replacement", err)
	if len(locsAfter) != 1 || locsAfter[0].AnchorIdentity != originalIdentity || locsAfter[0].Available() {
		t.Fatalf("location after replacement = %+v, want unchanged identity %q and Available=false", locsAfter, originalIdentity)
	}

	// 6. Missing source_chat_locations returns structured 404 editor_document_not_found.
	_, err = f.h.SourceLedger.LedgerDB().ExecContext(t.Context(), `DELETE FROM source_chat_locations WHERE session_id = ?`, chatID)
	testutil.FailErr(t, "delete chat locations", err)
	assertStructuredAPIError(t, "missing chat location", open(wire.OpenEditorDocumentRequest{FileID: file.FileID}), wire.ApiErrorCodeEditorDocumentNotFound)
}
