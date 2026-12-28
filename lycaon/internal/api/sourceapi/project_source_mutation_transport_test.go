package sourceapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
)

func withChiAndProject(ctx context.Context, rctx *chi.Context, p *project.Project) context.Context {
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	return context.WithValue(ctx, sourceRequestProjectKey{}, p)
}

func TestHandleDeleteProjectSourceRejectsMalformedBaseSHA256Query(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", Path: root}},
	}
	m := &Mutations{
		responses:       &httpio.Responder{},
		SourceMutations: projectsource.NewSourceMutationService(nil, nil),
	}

	newReq := func(rawQuery string) *http.Request {
		req := httptest.NewRequest(http.MethodDelete, "/v1/projects/proj-1/source?"+rawQuery, nil)
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", p.ID)
		ctx := req.Context()
		ctx = withChiAndProject(ctx, rctx, p)
		return req.WithContext(ctx)
	}

	op1 := uuid.NewString()
	wEmpty := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wEmpty, newReq("path=a.txt&operation_id="+op1+"&base_sha256="))
	if wEmpty.Code != http.StatusBadRequest {
		t.Fatalf("empty base_sha256 status = %d, want 400; body=%s", wEmpty.Code, wEmpty.Body.String())
	}

	op2 := uuid.NewString()
	wDup := httptest.NewRecorder()
	m.HandleDeleteProjectSource(wDup, newReq("path=a.txt&operation_id="+op2+"&base_sha256=aaa&base_sha256=bbb"))
	if wDup.Code != http.StatusBadRequest {
		t.Fatalf("duplicate base_sha256 status = %d, want 400; body=%s", wDup.Code, wDup.Body.String())
	}
}

func TestHandleCreateProjectSourceEntryTransportContentEncodingValidation(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", Path: root}},
	}
	m := &Mutations{
		responses:       &httpio.Responder{},
		SourceMutations: projectsource.NewSourceMutationService(nil, nil),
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

	// Explicit empty content without encoding is rejected at transport boundary (400).
	wMissingEnc := post(`{"operation_id":"` + uuid.NewString() + `","path":"empty.txt","kind":"file","content":""}`)
	if wMissingEnc.Code != http.StatusBadRequest {
		t.Fatalf("explicit empty content without encoding status = %d, want 400; body=%s", wMissingEnc.Code, wMissingEnc.Body.String())
	}

	// Encoding without content is rejected at transport boundary (400).
	wMissingContent := post(`{"operation_id":"` + uuid.NewString() + `","path":"empty2.txt","kind":"file","encoding":"utf-8"}`)
	if wMissingContent.Code != http.StatusBadRequest {
		t.Fatalf("encoding without content status = %d, want 400; body=%s", wMissingContent.Code, wMissingContent.Body.String())
	}

	// Folder with content is rejected at transport boundary (400).
	wFolderContent := post(`{"operation_id":"` + uuid.NewString() + `","path":"dir1","kind":"folder","content":"","encoding":"utf-8"}`)
	if wFolderContent.Code != http.StatusBadRequest {
		t.Fatalf("folder with content status = %d, want 400; body=%s", wFolderContent.Code, wFolderContent.Body.String())
	}
}
