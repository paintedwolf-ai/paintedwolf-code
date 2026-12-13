package escape

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/app"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var pathParamPattern = regexp.MustCompile(`\{[^}]+\}`)

func materializeOperationPath(pattern string) string {
	return pathParamPattern.ReplaceAllString(pattern, "00000000-0000-0000-0000-000000000001")
}

// C11 L1: Every /v1 operation in the generated operation catalog refuses
// requests with no bearer token and with a wrong bearer token (401) without
// handler side effects, while an authenticated request succeeds.
func TestLocalProcessEscapeL1_EveryV1OperationRequiresBearerToken(t *testing.T) {
	t.Parallel()
	srv := contractfixture.NewTestServer(t)

	catalog := api.OperationCatalog()
	v1Count := 0
	for _, op := range catalog {
		if !strings.HasPrefix(op.Path, "/v1/") {
			continue
		}
		v1Count++
		target := materializeOperationPath(op.Path)

		for _, authCase := range []struct {
			name   string
			header string
		}{
			{name: "missing_token", header: ""},
			{name: "wrong_token", header: "Bearer wrong-token-value"},
		} {
			var body io.Reader
			if op.Method == http.MethodPost || op.Method == http.MethodPut || op.Method == http.MethodPatch {
				body = strings.NewReader(`{"name":"unauth-probe"}`)
			}
			req := httptest.NewRequestWithContext(t.Context(), op.Method, target, body)
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			if authCase.header != "" {
				req.Header.Set("Authorization", authCase.header)
			}
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s (%s %s) [%s]: status = %d, want 401", op.ID, op.Method, target, authCase.name, rec.Code)
			}
		}
	}
	if v1Count == 0 {
		t.Fatal("operation catalog contained zero /v1 operations")
	}

	// Verify no handler side effects occurred (still zero projects and zero
	// sessions) and that ordinary authenticated requests succeed.
	authedProjects := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/projects", nil)
	authedProjects.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	projectsRec := httptest.NewRecorder()
	srv.ServeHTTP(projectsRec, authedProjects)
	if projectsRec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /v1/projects = %d, want 200", projectsRec.Code)
	}
	var projectList struct {
		Projects []wire.Project `json:"projects"`
	}
	testutil.FailErr(t, "decode projects list", json.Unmarshal(projectsRec.Body.Bytes(), &projectList))
	if len(projectList.Projects) != 0 {
		t.Fatalf("unauthorized requests mutated state: found %d projects, want 0", len(projectList.Projects))
	}

	authedSessions := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/sessions", nil)
	authedSessions.Header.Set("Authorization", "Bearer "+api.TestAPIToken)
	sessionsRec := httptest.NewRecorder()
	srv.ServeHTTP(sessionsRec, authedSessions)
	if sessionsRec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /v1/sessions = %d, want 200", sessionsRec.Code)
	}
	var sessionList struct {
		Sessions []wire.Session `json:"sessions"`
	}
	testutil.FailErr(t, "decode sessions list", json.Unmarshal(sessionsRec.Body.Bytes(), &sessionList))
	if len(sessionList.Sessions) != 0 {
		t.Fatalf("unauthorized requests mutated state: found %d sessions, want 0", len(sessionList.Sessions))
	}
}

// C11 L2: Every profiling endpoint refuses requests without a bearer token or
// with a wrong token (401), while an authenticated request succeeds.
func TestLocalProcessEscapeL2_ProfilingEndpointsRequireBearerToken(t *testing.T) {
	t.Parallel()
	const token = "escape-suite-pprof-token"
	handler := app.AuthenticatedProfileHandler(token)

	endpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/debug/pprof/"},
		{http.MethodGet, "/debug/pprof/cmdline"},
		{http.MethodGet, "/debug/pprof/profile?seconds=1"},
		{http.MethodGet, "/debug/pprof/symbol"},
		{http.MethodPost, "/debug/pprof/symbol"},
		{http.MethodGet, "/debug/pprof/trace?seconds=1"},
	}

	for _, ep := range endpoints {
		for _, authCase := range []struct {
			name   string
			header string
		}{
			{name: "missing_token", header: ""},
			{name: "wrong_token", header: "Bearer wrong-pprof-token"},
		} {
			req := httptest.NewRequestWithContext(t.Context(), ep.method, ep.path, nil)
			if authCase.header != "" {
				req.Header.Set("Authorization", authCase.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("%s %s [%s]: status = %d, want 401", ep.method, ep.path, authCase.name, rec.Code)
			}
		}
	}

	// Ordinary authenticated profiling index request succeeds.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/debug/pprof/", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("authenticated GET /debug/pprof/ = %d, want 200", rec.Code)
	}
}
