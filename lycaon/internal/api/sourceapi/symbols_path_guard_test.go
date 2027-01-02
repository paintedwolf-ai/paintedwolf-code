package sourceapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHandleListProjectSourceSymbolsPreservesLeadingSpacesInPath(t *testing.T) {
	server := newSourceHandlerFixture(t)
	root := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package demo\nfunc RealSymbol() {}\n"), 0o600))

	proj, err := server.Analysis.ProjectRegistry.Create(t.Context(), project.CreateParams{
		Name:  "SymbolsPathGuard",
		Roots: []project.AttachRootParams{{Label: "main", Path: root}},
	})
	testutil.FailErr(t, "create project", err)

	callSymbols := func(rawPath string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/projects/"+proj.ID+"/source/symbols?path="+url.QueryEscape(rawPath), nil)
		route := chi.NewRouteContext()
		route.URLParams.Add("id", proj.ID)
		req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, route))
		rec := httptest.NewRecorder()
		server.Analysis.HandleListProjectSourceSymbols(rec, req)
		return rec
	}

	// Exact path returns a.go's symbols.
	exactRec := callSymbols("a.go")
	if exactRec.Code != http.StatusOK {
		t.Fatalf("exact path status = %d, want 200 (body=%s)", exactRec.Code, exactRec.Body.String())
	}

	// Leading-space path must not be trimmed to "a.go".
	spacedRec := callSymbols(" a.go")
	if spacedRec.Code != http.StatusNotFound {
		t.Fatalf("leading-space path status = %d, want 404 (body=%s)", spacedRec.Code, spacedRec.Body.String())
	}

	// Whitespace-only path is a literal non-empty path, not trimmed to empty.
	blankRec := callSymbols("   ")
	if blankRec.Code != http.StatusNotFound {
		t.Fatalf("whitespace-only path status = %d, want 404 (body=%s)", blankRec.Code, blankRec.Body.String())
	}

	// Empty path is rejected as missing.
	emptyRec := callSymbols("")
	if emptyRec.Code != http.StatusBadRequest {
		t.Fatalf("empty path status = %d, want 400 (body=%s)", emptyRec.Code, emptyRec.Body.String())
	}
}

func TestSourceAnalysisErrorMapsTextTooLarge(t *testing.T) {
	server := newSourceHandlerFixture(t)
	response := httptest.NewRecorder()
	server.Analysis.writeSourceAnalysisError(response, httptest.NewRequest(http.MethodGet, "/v1/projects", nil), projectsource.ErrSourceTextTooLarge)
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode analysis error", json.Unmarshal(response.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeSourceTextTooLarge {
		t.Fatalf("code = %s, want %s (status=%d)", body.Code, wire.ApiErrorCodeSourceTextTooLarge, response.Code)
	}
}
