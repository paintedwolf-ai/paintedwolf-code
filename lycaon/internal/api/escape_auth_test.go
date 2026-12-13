package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var escapePathParamPattern = regexp.MustCompile(`\{[^}]+\}`)

func materializeEscapeOperationPath(pattern string) string {
	return escapePathParamPattern.ReplaceAllString(pattern, "00000000-0000-0000-0000-000000000001")
}

// C11 L1: Every /v1 operation in the generated operation catalog refuses
// requests with no bearer token and with a wrong bearer token (401) without
// handler side effects, while an authenticated request succeeds.
func TestLocalProcessEscapeL1_EveryV1OperationRequiresBearerToken(t *testing.T) {
	t.Parallel()
	srv := NewServer(requiredTestDeps(t, Dependencies{}), nil, TestAPIToken)

	v1Count := 0
	for _, op := range allGeneratedOperations {
		if !strings.HasPrefix(op.Path, "/v1/") {
			continue
		}
		v1Count++
		target := materializeEscapeOperationPath(op.Path)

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

	authedProjects := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/projects", nil)
	authedProjects.Header.Set("Authorization", "Bearer "+TestAPIToken)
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

	authedSession := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/sessions/00000000-0000-0000-0000-000000000001", nil)
	authedSession.Header.Set("Authorization", "Bearer "+TestAPIToken)
	sessionRec := httptest.NewRecorder()
	srv.ServeHTTP(sessionRec, authedSession)
	if sessionRec.Code != http.StatusNotFound {
		t.Fatalf("authenticated GET dummy session = %d, want 404 (no session side effects)", sessionRec.Code)
	}
}
