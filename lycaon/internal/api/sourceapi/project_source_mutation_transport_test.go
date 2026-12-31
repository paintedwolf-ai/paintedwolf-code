package sourceapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func withChiAndProject(ctx context.Context, rctx *chi.Context, p *project.Project) context.Context {
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	return context.WithValue(ctx, sourceRequestProjectKey{}, p)
}

func decodeAPIError(t *testing.T, w *httptest.ResponseRecorder) wire.ErrorResponse {
	t.Helper()
	var resp wire.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode error response (status=%d body=%q): %v", w.Code, w.Body.String(), err)
	}
	return resp
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestHandleDeleteProjectSourceTransportValidationAndGuardedDelete(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	original := []byte("hello\n")
	filePath := filepath.Join(root, "a.txt")
	if err := os.WriteFile(filePath, original, 0o600); err != nil {
		t.Fatalf("write disposable file: %v", err)
	}
	realSHA := sha256HexBytes(original)
	otherSHA := sha256HexBytes([]byte("different-content\n"))

	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", Path: root, IsPrimary: true, Kind: project.RootKindAttached}},
	}
	resp := &httpio.Responder{}
	svc := projectsource.NewSourceMutationService(nil, nil)
	trashDir := t.TempDir()
	svc.Effects.SetTrashMover(func(_ context.Context, absPath string) (desktoptrash.Receipt, error) {
		dest := filepath.Join(trashDir, filepath.Base(absPath)+"-"+uuid.NewString())
		if err := os.Rename(absPath, dest); err != nil {
			return desktoptrash.Receipt{}, err
		}
		return desktoptrash.Receipt{Path: dest}, nil
	})
	m := &Mutations{
		responses:       resp,
		Workspace:       &Workspace{responses: resp},
		SourceMutations: svc,
	}

	assertIntact := func(step string) {
		t.Helper()
		got, err := os.ReadFile(filePath)
		if err != nil {
			t.Fatalf("%s: expected disposable file to remain intact: %v", step, err)
		}
		if !bytes.Equal(got, original) {
			t.Fatalf("%s: file bytes changed = %q, want %q", step, got, original)
		}
	}

	newReq := func(rawQuery string) *http.Request {
		req := httptest.NewRequest(http.MethodDelete, "/v1/projects/proj-1/source?"+rawQuery, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", p.ID)
		return req.WithContext(withChiAndProject(req.Context(), rctx, p))
	}

	// 1. Present empty base_sha256 is rejected with 400 invalid_query on param base_sha256.
	wEmpty := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wEmpty, newReq("path=a.txt&operation_id="+uuid.NewString()+"&base_sha256="))
	if wEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty base_sha256 status = %d, want 400; body=%s", wEmpty.Code, wEmpty.Body.String())
	}
	errEmpty := decodeAPIError(t, wEmpty)
	if errEmpty.Code != wire.ApiErrorCodeInvalidQuery || errEmpty.Details["param"] != "base_sha256" {
		t.Fatalf("empty base_sha256 error = %+v, want invalid_query param=base_sha256", errEmpty)
	}
	assertIntact("empty base_sha256")

	// 2. Duplicate individually well-formed base_sha256 values are rejected with 400 invalid_query.
	wDup := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wDup, newReq("path=a.txt&operation_id="+uuid.NewString()+"&base_sha256="+realSHA+"&base_sha256="+otherSHA))
	if wDup.Code != http.StatusBadRequest {
		t.Fatalf("duplicate base_sha256 status = %d, want 400; body=%s", wDup.Code, wDup.Body.String())
	}
	errDup := decodeAPIError(t, wDup)
	if errDup.Code != wire.ApiErrorCodeInvalidQuery || errDup.Details["param"] != "base_sha256" {
		t.Fatalf("duplicate base_sha256 error = %+v, want invalid_query param=base_sha256", errDup)
	}
	assertIntact("duplicate base_sha256")

	// 3. Malformed URL encoding in query string is rejected rather than silently dropped by URL.Query().
	wBadEscape := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wBadEscape, newReq("path=a.txt&operation_id="+uuid.NewString()+"&base_sha256=%ZZ"))
	if wBadEscape.Code != http.StatusBadRequest {
		t.Fatalf("malformed query escape status = %d, want 400; body=%s", wBadEscape.Code, wBadEscape.Body.String())
	}
	errBadEscape := decodeAPIError(t, wBadEscape)
	if errBadEscape.Code != wire.ApiErrorCodeInvalidQuery {
		t.Fatalf("malformed query escape error = %+v, want invalid_query", errBadEscape)
	}
	assertIntact("malformed query escape")

	// 4. Guarded mismatch reaches service, refuses with 409 source_write_conflict, and leaves bytes intact.
	wConflict := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wConflict, newReq("path=a.txt&operation_id="+uuid.NewString()+"&base_sha256="+otherSHA))
	if wConflict.Code != http.StatusConflict {
		t.Fatalf("mismatched base_sha256 status = %d, want 409; body=%s", wConflict.Code, wConflict.Body.String())
	}
	errConflict := decodeAPIError(t, wConflict)
	if errConflict.Code != wire.ApiErrorCodeSourceWriteConflict {
		t.Fatalf("mismatched base_sha256 error = %+v, want source_write_conflict", errConflict)
	}
	assertIntact("guarded conflict")

	// 5. Nearly identical valid request with matching realSHA reaches service and deletes the file.
	wValid := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wValid, newReq("path=a.txt&operation_id="+uuid.NewString()+"&base_sha256="+realSHA))
	if wValid.Code != http.StatusNoContent {
		t.Fatalf("valid guarded delete status = %d, want 204; body=%s", wValid.Code, wValid.Body.String())
	}
	if _, err := os.Stat(filePath); !os.IsNotExist(err) {
		t.Fatalf("expected disposable file to be deleted after matching guarded request, stat err = %v", err)
	}
}

func TestCommittedFileOutcomeMatchesLiveResponsesAcrossAllSixOperations(t *testing.T) {
	ops := Operations{
		CreateProjectSourceEntry: Operation{ID: "createProjectSourceEntry", Method: http.MethodPost, Path: "/v1/projects/{id}/source"},
		DeleteProjectSource:      Operation{ID: "deleteProjectSource", Method: http.MethodDelete, Path: "/v1/projects/{id}/source"},
		CopyProjectSource:        Operation{ID: "copyProjectSource", Method: http.MethodPost, Path: "/v1/projects/{id}/source/copy"},
		RenameProjectSource:      Operation{ID: "renameProjectSource", Method: http.MethodPost, Path: "/v1/projects/{id}/source/rename"},
		UndoProjectSourceHistory: Operation{ID: "undoProjectSourceHistory", Method: http.MethodPost, Path: "/v1/projects/{id}/source/history/undo"},
		RedoProjectSourceHistory: Operation{ID: "redoProjectSourceHistory", Method: http.MethodPost, Path: "/v1/projects/{id}/source/history/redo"},
	}
	m := &Mutations{operations: ops}

	mustRaw := func(v any) json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal %T: %v", v, err)
		}
		return raw
	}

	// 1. Create (201 + ProjectSourceEntryCreatedResponse)
	sizeBytes := int64(5)
	createVal := projectsource.SourceEntryCreateResult{Path: "dir/new.txt", SHA256: "abc123", SizeBytes: &sizeBytes}
	createOut, err := m.committedFileOutcome(fileops.Request{Operation: ops.CreateProjectSourceEntry.ID}, mustRaw(createVal))
	if err != nil || createOut.Status != http.StatusCreated {
		t.Fatalf("create outcome = (%+v, %v), want 201", createOut, err)
	}
	var gotCreate wire.ProjectSourceEntryCreatedResponse
	if err := json.Unmarshal([]byte(createOut.Body), &gotCreate); err != nil {
		t.Fatalf("decode create body: %v", err)
	}
	wantCreate := projectSourceEntryCreatedResponse(createVal)
	if gotCreate.Path != wantCreate.Path || gotCreate.SHA256 != wantCreate.SHA256 ||
		(gotCreate.SizeBytes == nil) != (wantCreate.SizeBytes == nil) ||
		(gotCreate.SizeBytes != nil && *gotCreate.SizeBytes != *wantCreate.SizeBytes) {
		t.Fatalf("create body = %+v, want %+v", gotCreate, wantCreate)
	}

	// 2. Copy & 3. Rename (200 + ProjectSourceLifecycleResponse)
	for _, opID := range []string{ops.CopyProjectSource.ID, ops.RenameProjectSource.ID} {
		lcVal := projectsource.SourceLifecycleResult{RootID: "r1", Path: "dest/folder"}
		out, err := m.committedFileOutcome(fileops.Request{Operation: opID}, mustRaw(lcVal))
		if err != nil || out.Status != http.StatusOK {
			t.Fatalf("%s outcome = (%+v, %v), want 200", opID, out, err)
		}
		var got wire.ProjectSourceLifecycleResponse
		if err := json.Unmarshal([]byte(out.Body), &got); err != nil {
			t.Fatalf("decode %s body: %v", opID, err)
		}
		want := wire.ProjectSourceLifecycleResponse{RootID: lcVal.RootID, Path: lcVal.Path}
		if got != want {
			t.Fatalf("%s body = %+v, want %+v", opID, got, want)
		}
	}

	// 4. Undo & 5. Redo including folder move (IsDir + FromPath)
	for _, opID := range []string{ops.UndoProjectSourceHistory.ID, ops.RedoProjectSourceHistory.ID} {
		histVal := projectsource.SourceHistoryMutationResult{
			EntryID:  "entry-folder-1",
			RootID:   "r1",
			Path:     "new-dir",
			FromPath: "old-dir",
			Op:       string(wire.SourceChangeOpRename),
			IsDir:    true,
		}
		out, err := m.committedFileOutcome(fileops.Request{Operation: opID}, mustRaw(histVal))
		if err != nil || out.Status != http.StatusOK {
			t.Fatalf("%s outcome = (%+v, %v), want 200", opID, out, err)
		}
		var got wire.SourceHistoryMutationResponse
		if err := json.Unmarshal([]byte(out.Body), &got); err != nil {
			t.Fatalf("decode %s body: %v", opID, err)
		}
		want := wire.SourceHistoryMutationResponse{
			EntryID: histVal.EntryID, RootID: histVal.RootID, Path: histVal.Path,
			FromPath: histVal.FromPath, Op: wire.SourceChangeOp(histVal.Op), IsDir: histVal.IsDir,
		}
		if got != want {
			t.Fatalf("%s body = %+v, want %+v", opID, got, want)
		}
	}

	// 6. Delete (204 + empty body)
	delOut, err := m.committedFileOutcome(fileops.Request{Operation: ops.DeleteProjectSource.ID}, nil)
	if err != nil || delOut.Status != http.StatusNoContent || delOut.Body != "" {
		t.Fatalf("delete outcome = (%+v, %v), want 204 with empty body", delOut, err)
	}
}

func TestHandleCreateProjectSourceEntryTransportContentEncodingValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", Path: root, IsPrimary: true, Kind: project.RootKindAttached}},
	}
	resp := &httpio.Responder{}
	svc := projectsource.NewSourceMutationService(nil, nil)
	trashDir := t.TempDir()
	svc.Effects.SetTrashMover(func(_ context.Context, absPath string) (desktoptrash.Receipt, error) {
		dest := filepath.Join(trashDir, filepath.Base(absPath)+"-"+uuid.NewString())
		if err := os.Rename(absPath, dest); err != nil {
			return desktoptrash.Receipt{}, err
		}
		return desktoptrash.Receipt{Path: dest}, nil
	})
	m := &Mutations{
		responses:       resp,
		Workspace:       &Workspace{responses: resp},
		SourceMutations: svc,
	}

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/proj-1/source", bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", p.ID)
		req = req.WithContext(withChiAndProject(req.Context(), rctx, p))
		w := httptest.NewRecorder()
		m.HandleCreateProjectSourceEntry(w, req)
		return w
	}

	// 1. Explicit empty content without encoding is rejected at transport boundary
	// with invalid_request and no file created.
	wMissingEnc := post(`{"operation_id":"` + uuid.NewString() + `","path":"empty-no-enc.txt","kind":"file","content":""}`)
	if wMissingEnc.Code != http.StatusBadRequest {
		t.Fatalf("explicit empty content without encoding status = %d, want 400; body=%s", wMissingEnc.Code, wMissingEnc.Body.String())
	}
	if errResp := decodeAPIError(t, wMissingEnc); errResp.Code != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("explicit empty content without encoding error = %+v, want invalid_request", errResp)
	}
	if _, err := os.Stat(filepath.Join(root, "empty-no-enc.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected empty-no-enc.txt should not exist, stat err = %v", err)
	}

	// 2. Explicit empty content WITH utf-8 encoding succeeds (201), creates a 0-byte file, and returns empty SHA-256.
	wEmptyValid := post(`{"operation_id":"` + uuid.NewString() + `","path":"empty-valid.txt","kind":"file","content":"","encoding":"utf-8"}`)
	if wEmptyValid.Code != http.StatusCreated {
		t.Fatalf("explicit empty content with encoding status = %d, want 201; body=%s", wEmptyValid.Code, wEmptyValid.Body.String())
	}
	var created wire.ProjectSourceEntryCreatedResponse
	if err := json.Unmarshal(wEmptyValid.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode created response: %v", err)
	}
	emptySHA := sha256HexBytes(nil)
	if created.Path != "empty-valid.txt" || created.SHA256 != emptySHA || created.SizeBytes == nil || *created.SizeBytes != 0 {
		t.Fatalf("created response = %+v, want path=empty-valid.txt sha256=%s size_bytes=0", created, emptySHA)
	}
	gotEmpty, err := os.ReadFile(filepath.Join(root, "empty-valid.txt"))
	if err != nil || len(gotEmpty) != 0 {
		t.Fatalf("created empty-valid.txt bytes=%q err=%v", gotEmpty, err)
	}

	// 3. Encoding without content is rejected at transport boundary with invalid_request and no file created.
	wMissingContent := post(`{"operation_id":"` + uuid.NewString() + `","path":"enc-no-content.txt","kind":"file","encoding":"utf-8"}`)
	if wMissingContent.Code != http.StatusBadRequest {
		t.Fatalf("encoding without content status = %d, want 400; body=%s", wMissingContent.Code, wMissingContent.Body.String())
	}
	if errResp := decodeAPIError(t, wMissingContent); errResp.Code != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("encoding without content error = %+v, want invalid_request", errResp)
	}
	if _, err := os.Stat(filepath.Join(root, "enc-no-content.txt")); !os.IsNotExist(err) {
		t.Fatalf("rejected enc-no-content.txt should not exist, stat err = %v", err)
	}

	// 4. Folder with content and encoding is rejected at transport boundary with invalid_request and no folder created.
	wFolderContent := post(`{"operation_id":"` + uuid.NewString() + `","path":"dir1","kind":"folder","content":"","encoding":"utf-8"}`)
	if wFolderContent.Code != http.StatusBadRequest {
		t.Fatalf("folder with content status = %d, want 400; body=%s", wFolderContent.Code, wFolderContent.Body.String())
	}
	if errResp := decodeAPIError(t, wFolderContent); errResp.Code != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("folder with content error = %+v, want invalid_request", errResp)
	}
	if _, err := os.Stat(filepath.Join(root, "dir1")); !os.IsNotExist(err) {
		t.Fatalf("rejected dir1 should not exist, stat err = %v", err)
	}
}

func durableTestOperations() Operations {
	return Operations{
		CopyProjectSource:        Operation{ID: "copyProjectSource", Method: http.MethodPost, Path: "/v1/projects/{id}/source/copy"},
		CreateProjectSourceEntry: Operation{ID: "createProjectSourceEntry", Method: http.MethodPost, Path: "/v1/projects/{id}/source/entries"},
		DeleteProjectSource:      Operation{ID: "deleteProjectSource", Method: http.MethodDelete, Path: "/v1/projects/{id}/source"},
		RedoProjectSourceHistory: Operation{ID: "redoProjectSourceHistory", Method: http.MethodPost, Path: "/v1/projects/{id}/source/history/redo"},
		RenameProjectSource:      Operation{ID: "renameProjectSource", Method: http.MethodPost, Path: "/v1/projects/{id}/source/rename"},
		UndoProjectSourceHistory: Operation{ID: "undoProjectSourceHistory", Method: http.MethodPost, Path: "/v1/projects/{id}/source/history/undo"},
	}
}

func assertPanics(t *testing.T, label string, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatalf("%s: expected panic, got none", label)
		}
	}()
	fn()
}

func TestSourceRequestHandlerPanicsOnUndeclaredOrMismatchedOperation(t *testing.T) {
	ops := durableTestOperations()
	m := &Mutations{operations: ops}
	noop := func(http.ResponseWriter, *http.Request) {}

	assertPanics(t, "undeclared operation ID", func() {
		m.SourceRequestHandler(Operation{
			ID:     "replaceProjectSource",
			Method: http.MethodPut,
			Path:   "/v1/projects/{id}/source",
		}, noop)
	})

	assertPanics(t, "declared ID with mismatched method", func() {
		m.SourceRequestHandler(Operation{
			ID:     ops.DeleteProjectSource.ID,
			Method: http.MethodPost,
			Path:   ops.DeleteProjectSource.Path,
		}, noop)
	})

	assertPanics(t, "declared ID with mismatched path", func() {
		m.SourceRequestHandler(Operation{
			ID:     ops.DeleteProjectSource.ID,
			Method: ops.DeleteProjectSource.Method,
			Path:   "/v1/projects/{id}/source/other",
		}, noop)
	})
}

func TestSourceRequestHandlerPanicsOnDuplicateRegistration(t *testing.T) {
	ops := durableTestOperations()
	m := &Mutations{operations: ops}
	called := ""
	first := func(http.ResponseWriter, *http.Request) { called = "first" }
	second := func(http.ResponseWriter, *http.Request) { called = "second" }

	m.SourceRequestHandler(ops.DeleteProjectSource, first)
	assertPanics(t, "duplicate durable operation registration", func() {
		m.SourceRequestHandler(ops.DeleteProjectSource, second)
	})

	_, handler, ok := m.sourceRequestOperation(ops.DeleteProjectSource.ID)
	if !ok {
		t.Fatalf("expected %q to remain registered after rejected duplicate", ops.DeleteProjectSource.ID)
	}
	handler(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/v1/projects/p1/source", nil))
	if called != "first" {
		t.Fatalf("registered handler after rejected duplicate = %q, want %q", called, "first")
	}
}
