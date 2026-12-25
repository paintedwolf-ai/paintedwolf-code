package security

import (
	"github.com/lycaon/lycaon/internal/workeridentity"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerseed"

	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// workspace_key reads unpromoted files from the worker branch strictly without fallback.
func TestProjectSourceReadsLiveWorkerOverlay(t *testing.T) {
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL

	projectDir := t.TempDir()
	project := CreateAPIProjectAtPath(t, base, projectDir)
	session := CreateSessionForProjectHTTP(t, h.Server, project.ID, wire.SessionPostureBuild)

	sent := workerseed.Send(t, h.DB, h.Workers.Queue, wire.WorkerTask{
		AgentType:       "implementer",
		Prompt:          "fixture",
		Brief:           "fixture",
		ProjectID:       project.ID,
		ParentSessionID: session.ID,
		WorkspacePath:   projectDir,
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	workerID := sent.JobID
	workspaceKey := workeridentity.WorkspaceKey(project.ID, sent.WorkerID, workerID)

	// The first isolating operation provisions the private branch.
	claimed, err := h.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID:       project.ID,
		ClaimedBy:       "source-branch-test",
		ExecutionTarget: wire.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim write worker", err)
	if claimed.ID != workerID {
		t.Fatalf("claimed %q want %q", claimed.ID, workerID)
	}
	if strings.TrimSpace(claimed.WorkspaceRoot) != "" {
		t.Fatal("ClaimNext must not provision a private branch")
	}
	claimed, err = h.Workers.Queue.Branches.ClaimWorkerBranch(t.Context(), workerID)
	testutil.FailErr(t, "ClaimWorkerBranch", err)
	overlayDir := claimed.WorkspaceRoot
	if overlayDir == "" {
		t.Fatal("ClaimWorkerBranch returned empty overlay workspace root")
	}
	if overlayDir == projectDir {
		t.Fatal("overlay root must not be the project root")
	}

	const rel = "internal/cli/root.go"
	const content = "package cli\n"
	abs := filepath.Join(overlayDir, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(filepath.Dir(abs), 0o755))
	testutil.FailErr(t, "write overlay", os.WriteFile(abs, []byte(content), 0o644))

	sourcePath := func(query url.Values) string {
		return "/v1/projects/" + project.ID + "/source?" + query.Encode()
	}

	t.Run("without workspace_key the project roots do not have it yet", func(t *testing.T) {
		getJSON[map[string]any](t, base, sourcePath(url.Values{
			"path": {rel},
		}), http.StatusNotFound)
	})

	t.Run("workspace_key serves the file as the worker left it", func(t *testing.T) {
		assertWorkerSourceOverlay(t, h, project.ID, workerID, overlayDir, abs)
		got := getJSON[wire.ProjectSourceReadResponse](t, base, sourcePath(url.Values{
			"path":          {rel},
			"session_id":    {session.ID},
			"workspace_key": {workspaceKey},
		}), http.StatusOK)
		if got.Path != rel {
			t.Fatalf("path = %q want %q", got.Path, rel)
		}
		if got.Content != content {
			t.Fatalf("content = %q want %q", got.Content, content)
		}
		if got.Writable {
			t.Fatal("worker source read must return writable: false")
		}
		if got.WorkspaceKey != workspaceKey || got.Incarnation == "" {
			t.Fatalf("missing workspace metadata: %+v", got)
		}
	})

	t.Run("a branch never widens the jail", func(t *testing.T) {
		getJSON[map[string]any](t, base, sourcePath(url.Values{
			"path":          {"/etc/passwd"},
			"session_id":    {session.ID},
			"workspace_key": {workspaceKey},
		}), http.StatusForbidden)
	})

	t.Run("retired worker_id is rejected with 400 invalid_request", func(t *testing.T) {
		errBody := getJSON[wire.ErrorResponse](t, base, sourcePath(url.Values{
			"path":      {rel},
			"worker_id": {workerID},
		}), http.StatusBadRequest)
		if errBody.Code != wire.ApiErrorCodeInvalidRequest {
			t.Fatalf("code = %q want invalid_request", errBody.Code)
		}
	})

	t.Run("unknown workspace_key never falls back to the project file", func(t *testing.T) {
		landed := filepath.Join(projectDir, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir primary", os.MkdirAll(filepath.Dir(landed), 0o755))
		testutil.FailErr(t, "write primary", os.WriteFile(landed, []byte(content), 0o644))

		errBody := getJSON[wire.ErrorResponse](t, base, sourcePath(url.Values{
			"path":          {rel},
			"session_id":    {session.ID},
			"workspace_key": {"3f2a1b0c-0000-4000-8000-000000000000"},
		}), http.StatusNotFound)
		if errBody.Code != wire.ApiErrorCodeWorkerWorkspaceNotFound {
			t.Fatalf("code = %q want worker_workspace_not_found", errBody.Code)
		}
	})
}

// Overlay reads must retain the claimed branch and its attached root identities.
func assertWorkerSourceOverlay(t *testing.T, h *wiring.Harness, projectID, workerID, expectedRoot, file string) {
	t.Helper()
	task, ok := h.Workers.Tasks.Get(workerID)
	if !ok || task == nil || filepath.Clean(task.WorkspaceRoot) != filepath.Clean(expectedRoot) {
		t.Fatalf("claimed worker branch lookup lost its root: found=%t task=%+v want=%q", ok, task, expectedRoot)
	}
	roots, err := workspace.BranchRootRefs(expectedRoot)
	testutil.FailErr(t, "read claimed branch roots", err)
	current, err := h.Server.Sources.Workspace.ProjectRegistry.Get(t.Context(), projectID)
	testutil.FailErr(t, "read current project roots", err)
	if len(roots) != 1 || len(current.Roots) != 1 || roots[0].ID != current.Roots[0].ID {
		t.Fatalf("branch root identity differs from attached project: branch=%+v project=%+v", roots, current.Roots)
	}
	if filepath.Clean(roots[0].Path) != filepath.Clean(expectedRoot) {
		t.Fatalf("branch root path = %q, want %q", roots[0].Path, expectedRoot)
	}
	info, err := os.Stat(file)
	testutil.FailErr(t, "stat worker overlay source", err)
	if !info.Mode().IsRegular() {
		t.Fatalf("worker overlay source is not a regular file: %v", info.Mode())
	}
}
