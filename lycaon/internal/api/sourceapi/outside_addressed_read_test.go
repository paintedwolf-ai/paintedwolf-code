//go:build darwin || linux

package sourceapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestOutsideMetadataAndImageReadsRequireHeldIdentity(t *testing.T) {
	db := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(db)
	server := newSourceHandlerFixture(t, func(deps *Deps) {
		deps.SessionStore, deps.ProjectRegistry = sessions, project.NewSQLRegistry(db)
		deps.SourceLedger = sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	})
	p := sourceViewFixtureProject(t, server)
	ctx := testdbseed.OwnerCaller(t, t.Context(), db)
	chat, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create chat", err)
	dir := filepath.Join(t.TempDir(), "observed")
	testutil.FailErr(t, "make observed folder", os.Mkdir(dir, 0o700))
	image := filepath.Join(dir, "diagram.svg")
	const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="2" height="2"><rect width="2" height="2"/></svg>`
	testutil.FailErr(t, "write outside image", os.WriteFile(image, []byte(svg), 0o600))
	opened := readOpenedFile(t, callSourceViewHandlerAs(t, ctx, server.Workspace.HandleOpenOutsideFile, p.ID, "",
		wire.OpenOutsideFileRequest{SessionID: chat.ID, Path: image}))

	router := chi.NewRouter()
	router.Get("/projects/{id}/source", server.Workspace.HandleGetProjectSource)
	router.Get("/projects/{id}/source/raw", server.Workspace.HandleGetProjectSourceRaw)
	read := func(endpoint string, query url.Values) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/projects/"+p.ID+"/source"+endpoint+"?"+query.Encode(), nil)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	pathQuery := url.Values{"root_id": {opened.RootID}, "path": {opened.Path}}
	idQuery := url.Values{"file_id": {opened.FileID}}
	for _, endpoint := range []string{"", "/raw"} {
		if code := sourceViewErrorCode(t, read(endpoint, pathQuery), http.StatusForbidden); code != wire.ApiErrorCodeSourcePathDenied {
			t.Fatalf("outside path read returned %q", code)
		}
		sourceViewErrorCode(t, read(endpoint, url.Values{"file_id": {uuid.NewString()}}), http.StatusNotFound)
		sourceViewErrorCode(t, read(endpoint, url.Values{"file_id": {opened.FileID}, "path": {image}}), http.StatusBadRequest)
		if response := read(endpoint, idQuery); response.Code != http.StatusOK {
			t.Fatalf("held read %q = %d %s", endpoint, response.Code, response.Body.String())
		}
	}
	if raw := read("/raw", idQuery); raw.Body.String() != svg || raw.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("held image = %q, %q", raw.Header().Get("Content-Type"), raw.Body.String())
	}

	testutil.FailErr(t, "move observed folder", os.Rename(dir, dir+"-old"))
	testutil.FailErr(t, "replace observed folder", os.Mkdir(dir, 0o700))
	testutil.FailErr(t, "write replacement image", os.WriteFile(image, []byte(svg), 0o600))
	sourceViewErrorCode(t, read("", idQuery), http.StatusForbidden)
	sourceViewErrorCode(t, read("/raw", idQuery), http.StatusForbidden)
}

func assertStructuredReadError(t *testing.T, label string, rec *httptest.ResponseRecorder, wantCode wire.ApiErrorCode) {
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

func TestOutsideReadErrorContractsAndUnavailableLocationPreservation(t *testing.T) {
	db := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(db)
	server := newSourceHandlerFixture(t, func(deps *Deps) {
		deps.SessionStore, deps.ProjectRegistry = sessions, project.NewSQLRegistry(db)
		deps.SourceLedger = sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	})
	p := sourceViewFixtureProject(t, server)
	ctx := testdbseed.OwnerCaller(t, t.Context(), db)
	chat, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create chat", err)

	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve outside base", err)
	dir := filepath.Join(base, "observed")
	testutil.FailErr(t, "make observed folder", os.Mkdir(dir, 0o700))
	note := filepath.Join(dir, "note.txt")
	testutil.FailErr(t, "write outside note", os.WriteFile(note, []byte("hello outside\n"), 0o600))

	opened := readOpenedFile(t, callSourceViewHandlerAs(t, ctx, server.Workspace.HandleOpenOutsideFile, p.ID, "",
		wire.OpenOutsideFileRequest{SessionID: chat.ID, Path: note}))

	router := chi.NewRouter()
	router.Get("/projects/{id}/source", server.Workspace.HandleGetProjectSource)
	router.Get("/projects/{id}/source/raw", server.Workspace.HandleGetProjectSourceRaw)
	read := func(endpoint string, query url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/projects/"+p.ID+"/source"+endpoint+"?"+query.Encode(), nil)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. Direct outside path without file_id returns structured 403 source_path_denied.
	assertStructuredReadError(t, "unheld path read", read("", url.Values{"root_id": {opened.RootID}, "path": {opened.Path}}), wire.ApiErrorCodeSourcePathDenied)

	idQuery := url.Values{"file_id": {opened.FileID}}

	// 2. Revoked permissions return structured 403 source_path_denied (not 500).
	if os.Geteuid() != 0 {
		testutil.FailErr(t, "revoke permissions", os.Chmod(note, 0o000))
		t.Cleanup(func() { _ = os.Chmod(note, 0o600) })
		assertStructuredReadError(t, "revoked read", read("", idQuery), wire.ApiErrorCodeSourcePathDenied)
		assertStructuredReadError(t, "revoked raw read", read("/raw", idQuery), wire.ApiErrorCodeSourcePathDenied)
		testutil.FailErr(t, "restore permissions", os.Chmod(note, 0o600))
	}

	// 3. Symlink redirect returns structured 403 source_path_denied.
	redirect := filepath.Join(base, "other.txt")
	testutil.FailErr(t, "write redirect target", os.WriteFile(redirect, []byte("other\n"), 0o600))
	testutil.FailErr(t, "remove note", os.Remove(note))
	testutil.FailErr(t, "symlink note", os.Symlink(redirect, note))
	assertStructuredReadError(t, "symlink read", read("", idQuery), wire.ApiErrorCodeSourcePathDenied)
	testutil.FailErr(t, "remove symlink", os.Remove(note))

	// 4. Deleted on disk: live read returns 404 source_not_found, historical include_deleted=true still serves retained content.
	testutil.FailErr(t, "record deletion in ledger", server.Workspace.SourceLedger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: opened.RootID, Path: opened.Path},
		ProjectID:      p.ID, SessionID: chat.ID, FileID: opened.FileID,
		Origin: wire.SourceChangeOriginAgent, Op: wire.SourceChangeOpDelete, Before: []byte("hello outside\n"),
	}))
	assertStructuredReadError(t, "live read deleted", read("", idQuery), wire.ApiErrorCodeSourceNotFound)
	deletedRec := read("", url.Values{"file_id": {opened.FileID}, "include_deleted": {"true"}})
	if deletedRec.Code != http.StatusOK {
		t.Fatalf("include_deleted read = %d %s, want 200", deletedRec.Code, deletedRec.Body.String())
	}
	var deletedResp wire.ProjectSourceReadResponse
	testutil.FailErr(t, "decode deleted read", json.Unmarshal(deletedRec.Body.Bytes(), &deletedResp))
	if deletedResp.Deleted == nil || deletedResp.Deleted.Previous.Availability != "available" || deletedResp.Deleted.Previous.SizeBytes != int64(len("hello outside\n")) {
		t.Fatalf("historical deleted response = %+v", deletedResp)
	}

	// 5. Containing directory replaced: reads return 403, anchor identity is preserved (no silent rebind),
	// and tree view preserves the unavailable outside location (#3541).
	beforeLoc, err := server.Workspace.SourceLedger.ChatLocation(ctx, p.ID, opened.Location.ID)
	testutil.FailErr(t, "read location before replacement", err)
	testutil.FailErr(t, "move observed folder", os.Rename(dir, dir+"-old"))
	testutil.FailErr(t, "replace observed folder", os.Mkdir(dir, 0o700))
	testutil.FailErr(t, "write replacement note", os.WriteFile(note, []byte("impostor\n"), 0o600))
	assertStructuredReadError(t, "replaced dir read", read("", idQuery), wire.ApiErrorCodeSourcePathDenied)
	afterLoc, err := server.Workspace.SourceLedger.ChatLocation(ctx, p.ID, opened.Location.ID)
	testutil.FailErr(t, "read location after replacement", err)
	if afterLoc.AnchorIdentity != beforeLoc.AnchorIdentity || afterLoc.Available() {
		t.Fatalf("location after replacement = %+v, want unchanged identity %q and Available=false", afterLoc, beforeLoc.AnchorIdentity)
	}

	view := readSourceViewResponse(t, callSourceViewHandlerAs(t, ctx, server.Views.HandleCreateSourceView, p.ID, "", wire.SourceTreeViewCreate{
		Kind: "tree", ClientID: "window:main", OperationID: uuid.NewString(), WorkspaceID: p.WorkspaceID(),
		Intent: wire.SourceTreeIntent{ChatID: chat.ID},
	}), http.StatusCreated).Tree
	testutil.WaitFor(t, "tree view ready with unavailable outside location", func() bool {
		view = readSourceViewResponse(t, callSourceViewHandlerAs(t, ctx, server.Views.HandleGetSourceView, p.ID, view.ID, nil), http.StatusOK).Tree
		return view.State == "ready"
	})
	if len(view.OutsideLocations) != 1 || view.OutsideLocations[0].ID != opened.Location.ID || view.OutsideLocations[0].Available {
		t.Fatalf("tree view outside locations = %+v, want unavailable location %q preserved", view.OutsideLocations, opened.Location.ID)
	}

	// 6. Authorized explicit open (HandleOpenOutsideFile) on another valid outside file still works.
	freshDir := filepath.Join(base, "fresh")
	testutil.FailErr(t, "make fresh folder", os.Mkdir(freshDir, 0o700))
	freshFile := filepath.Join(freshDir, "ok.txt")
	testutil.FailErr(t, "write fresh file", os.WriteFile(freshFile, []byte("ok\n"), 0o600))
	freshOpened := readOpenedFile(t, callSourceViewHandlerAs(t, ctx, server.Workspace.HandleOpenOutsideFile, p.ID, "",
		wire.OpenOutsideFileRequest{SessionID: chat.ID, Path: freshFile}))
	if freshOpened.FileID == "" || !freshOpened.Location.Available {
		t.Fatalf("explicit open of valid outside file failed: %+v", freshOpened)
	}
}
