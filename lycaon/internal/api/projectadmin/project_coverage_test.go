package projectadmin

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/toolcontext"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type credentialIssueReader struct {
	tools.CredentialFiles
	projectID string
	root      project.Root
	issue     string
}

func (f credentialIssueReader) CredentialScreeningIssue(projectID, rootID, path string) string {
	if projectID == f.projectID && rootID == f.root.ID && path == f.root.Path {
		return f.issue
	}
	return ""
}

func TestProjectCoverageReportsOnlyTheAffectedRoot(t *testing.T) {
	registry := projecttest.NewRegistry(t)
	created, err := registry.Create(t.Context(), project.CreateParams{Roots: []project.AttachRootParams{
		{Path: t.TempDir(), Label: "Work"},
		{Path: t.TempDir(), Label: "Reference"},
	}})
	testutil.FailErr(t, "create project with two roots", err)
	var affected project.Root
	for _, root := range created.Roots {
		if root.Label == "Work" {
			affected = root
		}
	}
	failedPath := filepath.Join(affected.Path, "unreadable")
	denied := projectroot.DeniedCoverage(affected.Path, &fs.PathError{Op: "open", Path: failedPath, Err: fs.ErrPermission})
	if denied == nil {
		t.Fatal("fixture did not produce a root coverage error")
	}
	issue := denied.Message(affected.Label, "Credential screening is incomplete.")
	projects := &Projects{
		Registry: registry,
		Sessions: &session.Host{ToolContext: &toolcontext.Service{CredentialFiles: credentialIssueReader{
			projectID: created.ID, root: affected, issue: issue,
		}}},
		responses: &httpio.Responder{},
	}
	router := chi.NewRouter()
	router.Get("/projects/{id}", projects.HandleGetProject)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/projects/"+created.ID, nil)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("read project: %d %s", response.Code, response.Body.String())
	}
	var got wire.Project
	testutil.FailErr(t, "decode project", json.Unmarshal(response.Body.Bytes(), &got))
	issues := map[string]string{}
	for _, root := range got.Roots {
		issues[root.Label] = root.CredentialScreeningIssue
	}
	if len(issues) != 2 || issues["Work"] != issue || issues["Reference"] != "" {
		t.Fatalf("credential issue must follow its root: %v", issues)
	}

	trust := &Trust{Registry: registry, responses: &httpio.Responder{}}
	response = httptest.NewRecorder()
	trust.WriteProjectInventoryError(response, request, created.ID, denied)
	code := wire.ApiErrorCodeProjectInventoryUnavailable
	var failure wire.ErrorResponse
	testutil.FailErr(t, "decode trust error", json.Unmarshal(response.Body.Bytes(), &failure))
	if response.Code != code.HTTPStatus() || failure.Code != code ||
		!strings.Contains(failure.Message, `"Work"`) || strings.Contains(failure.Message, failedPath) {
		t.Fatalf("trust must report its affected root without the private path: %d %+v", response.Code, failure)
	}
}
