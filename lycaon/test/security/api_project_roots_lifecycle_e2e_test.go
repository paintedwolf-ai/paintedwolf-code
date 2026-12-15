package security

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestDetachThenReadDenied(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := httptest.NewServer(h.Server)
	t.Cleanup(srv.Close)
	base := srv.URL

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("hello"), 0o600); err != nil {
		testutil.FailErr(t, "write fixture file", err)
	}

	project := CreateAPIProjectAtPath(t, base, dir)
	if project.RootsGeneration != 0 {
		t.Fatalf("initial generation = %d want 0", project.RootsGeneration)
	}
	rootID := project.Roots[0].ID

	sess := OpenAPIPostJSON[struct {
		ID string `json:"id"`
	}](t, base, "/v1/sessions", nil,
		`{"project_id":"`+project.ID+`","posture":"build"}`, http.StatusAccepted)

	req := AuthedRequest(t, http.MethodDelete, "/v1/projects/"+project.ID+"/roots/"+rootID, nil)
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("detach status = %d body = %s", w.Code, w.Body.String())
	}

	updated := OpenAPIGetJSON[struct {
		Roots           []any `json:"roots"`
		RootsGeneration int   `json:"roots_generation"`
	}](t, base, "/v1/projects/{id}", map[string]string{"id": project.ID}, http.StatusOK)
	if len(updated.Roots) != 0 {
		t.Fatalf("roots = %d want 0 after detach", len(updated.Roots))
	}
	if updated.RootsGeneration != 1 {
		t.Fatalf("roots_generation = %d want 1", updated.RootsGeneration)
	}

	gotSess, err := h.Store.Sessions.Get(t.Context(), sess.ID)
	testutil.FailErr(t, "get session", err)
	if gotSess.WorkspaceRootID != "" {
		t.Fatalf("workspace_root_id = %q want empty", gotSess.WorkspaceRootID)
	}

	_, err = h.ToolRegistry.Run(t.Context(), "command", map[string]any{"command": "cat note.txt"}, tools.ToolContext{
		// An implementer may read, so only the missing roots refuse it.
		Identity: tools.InvocationIdentity{ProjectID: project.ID,
			SessionID: sess.ID, Agent: "implementer"},
		Source: tools.InvocationSource{Roots: nil},
	})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.ProjectHasNoRoots {
		t.Fatalf("read err = %v want PROJECT_HAS_NO_ROOTS", err)
	}
}

// admissionJSONPath quotes a filesystem path for a request body.
func admissionJSONPath(t *testing.T, path string) string {
	t.Helper()
	b, err := json.Marshal(path)
	if err != nil {
		t.Fatalf("quote %s: %v", path, err)
	}
	return string(b)
}

func assertProjectRootRegistered(t *testing.T, base, path string) {
	t.Helper()
	created := createAPIProject(t, base, `{"roots":[{"path":`+admissionJSONPath(t, path)+`}]}`)
	read := OpenAPIGetJSON[wire.Project](t, base, "/v1/projects/{id}", map[string]string{"id": created.ID}, http.StatusOK)
	for name, p := range map[string]wire.Project{"created": created, "read back": read} {
		if len(p.Roots) != 1 || p.Roots[0].ID == "" || p.Roots[0].ID != created.Roots[0].ID || p.Roots[0].Path != path {
			t.Fatalf("%s root %s = %+v, want the same attached identity", name, path, p.Roots)
		}
	}
}

func TestConfinementIntegrityProjectRootStateAncestorAttaches(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := httptest.NewServer(h.Server)
	t.Cleanup(srv.Close)
	ancestor := rootfacts.Install(t).ContainsState
	assertProjectRootRegistered(t, srv.URL, ancestor)
	if err := confine.ValidateAttachedWriteRoots([]string{ancestor}); err != nil {
		t.Fatalf("state ancestor standing boundary = %v, want allowed with path floors", err)
	}
}

func TestConfinementIntegrityDirectControlPlaneRootAttachesWithoutStandingWrite(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := httptest.NewServer(h.Server)
	t.Cleanup(srv.Close)
	cfg := fspath.CanonicalPath(os.Getenv("LYCAON_CONFIG_DIR"))
	if cfg == "" {
		t.Fatal("harness did not set LYCAON_CONFIG_DIR")
	}
	assertProjectRootRegistered(t, srv.URL, cfg)
	if err := confine.ValidateAttachedWriteRoots([]string{cfg}); err == nil || err.Code != confine.WriteRootCodeSecretStore {
		t.Fatalf("control-plane standing write boundary = %v", err)
	}
}
