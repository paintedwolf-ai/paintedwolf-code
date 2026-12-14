package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pycommandfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	wire "github.com/lycaon/lycaon/pkg/api"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestPortablePythonDenFilesAndRetainedOutputAPIReopen exercises the real
// production HTTP/API endpoints wired in app.Build:
//   - GET /v1/sessions/{id}/program-receipts/{execution_id} (Den activity + diffs + refusals + admissions)
//   - GET /v1/sessions/{id}/artifacts/{artifact_id} (retained overflow stdout)
//   - GET /v1/projects/{id}/source (Files content after reopen)
//
// It verifies live inspection, full server close & reopen from disk on the same
// data dir, and cross-session + cross-worker 403 Forbidden isolation at the
// exact HTTP/API boundary.
func TestPortablePythonDenFilesAndRetainedOutputAPIReopen(t *testing.T) {
	ctx := t.Context()
	cfgDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "app-python-api.db")
	mcpOverride := filepath.Join(t.TempDir(), "mcp-override.yaml")

	useStagedPythonImageInTestApp(t)
	t.Setenv(configdir.EnvConfigDir, cfgDir)
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "py-api-reopen-token")
	stagePythonFixtureWritePaths(t, "out.txt", "out2.txt")
	configtest.Overlay(t, map[config.Rel]string{
		config.DistroMCP: "providers:\n  - id: svca\n    command: \"true\"\n    args: []\n    enabled: false\n",
	})

	buildApp := func() *ServeApp {
		cfg := configuration.Config{
			DBPath:                    dbPath,
			ListenAddr:                "127.0.0.1:0",
			ConfigRoot:                configlayout.FindModuleRoot(),
			TestMCPConnector:          &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"svca": {{Name: "do"}}}},
			TestMCPGlobalOverridePath: mcpOverride,
		}
		appInst, err := Build(ctx, cfg)
		testutil.FailErr(t, "app.Build", err)
		if appInst.Commands == nil || appInst.Commands.PortablePython() == nil {
			t.Fatal("expected app.Build to auto-wire Portable Python service")
		}
		return appInst
	}

	wsDir := t.TempDir()
	wsDir, err := filepath.EvalSymlinks(wsDir)
	testutil.FailErr(t, "eval symlinks wsDir", err)
	testutil.FailErr(t, "seed input.txt", os.WriteFile(filepath.Join(wsDir, "input.txt"), []byte("hello-api\n"), 0o644))

	app1 := buildApp()
	ts1 := httptest.NewServer(app1.Server)

	// 1. Create project, owning coordinator session, unrelated coordinator session,
	// and two sibling child worker sessions under the same root with the SAME AgentType.
	proj := mustCreateProjectHTTP(t, ts1.URL, wsDir)
	ownerSess := mustCreateBuildSessionHTTP(t, ts1.URL, proj.ID)
	otherSess := mustCreateBuildSessionHTTP(t, ts1.URL, proj.ID)
	workerA, err := app1.Server.Admin.SessionAdmin.Transcript.SessionStore.CreateChild(ctx, &ownerSess, wire.SpawnChildRequest{
		AgentType: "implement",
		Prompt:    "worker A",
	})
	testutil.FailErr(t, "create worker A child session", err)
	workerB, err := app1.Server.Admin.SessionAdmin.Transcript.SessionStore.CreateChild(ctx, &ownerSess, wire.SpawnChildRequest{
		AgentType: "implement",
		Prompt:    "worker B sibling",
	})
	testutil.FailErr(t, "create worker B sibling child session", err)

	// 2. Execute Python read + workspace write + >65536B overflow stdout, and a
	// denied protected write through the real registered command tool.
	rootID := proj.Roots[0].ID
	mkTCFor := func(appInst *ServeApp, session *wire.Session, rootSessionID, callID string) tools.ToolContext {
		agent := session.AgentType
		if session.ID == rootSessionID {
			agent = toolcontract.CoordinatorProfileID
		}
		return tools.ToolContext{
			Turn: pythonCommandTurn(agent),
			Identity: tools.InvocationIdentity{
				ProjectID:     proj.ID,
				SessionID:     session.ID,
				RootSessionID: rootSessionID,
				Agent:         agent,
				ToolCallID:    callID,
			},
			Source: tools.InvocationSource{
				SourceWorkspaceKind: wire.SourceWorkspaceKindProject,
				ActiveRootID:        rootID,
				SourceLedger:        appInst.Server.Sources.Workspace.SourceLedger,
				Roots: []projectroot.RootRef{{
					ID:    rootID,
					Label: "main",
					Path:  wsDir,
				}},
			},
		}
	}

	for _, session := range []string{ownerSess.ID, workerA.ID} {
		seedPythonProgress(t, app1, proj.ID, session)
	}
	writeResp := runPythonCommand(t, app1, `txt = open("input.txt").read().strip(); open("out.txt", "w").write(txt + "-published\n"); print("R" * 80000)`, mkTCFor(app1, &ownerSess, ownerSess.ID, "call-api-write"))
	if !writeResp.clean || writeResp.artifactID == "" {
		t.Fatalf("missing completed stage or retained stdout: %+v", writeResp)
	}

	denyResp := runPythonCommand(t, app1, `open(".git/config", "w").write("bad")`, mkTCFor(app1, &ownerSess, ownerSess.ID, "call-api-deny"))
	if denyResp.clean || denyResp.stopCode != string(pythonruntime.StopEffectNotAllowed) {
		t.Fatalf("expected protected write refusal, got %+v", denyResp)
	}

	// Execute a Python call as Worker A (same AgentType "implement" as sibling Worker B).
	workerAResp := runPythonCommand(t, app1, `open("worker_a.txt", "w").write("from-worker-a\n"); print("W" * 80000)`, mkTCFor(app1, workerA, ownerSess.ID, "call-worker-a"))
	if !workerAResp.clean || workerAResp.artifactID == "" {
		t.Fatalf("missing completed stage or retained stdout: %+v", workerAResp)
	}

	// 3. Verify live HTTP/API access before reopen:
	// - Owner coordinator sees its activity/retained/file; unrelated session & workers are denied.
	// - Worker A sees its OWN activity/retained; sibling Worker B (same AgentType, same root) is denied!
	verifyAuthorizedPythonAPI(t, ts1.URL, proj.ID, ownerSess.ID, writeResp, denyResp, "out.txt", "hello-api-published", "R")
	verifyForbiddenPythonAPI(t, ts1.URL, otherSess.ID, writeResp.executionID, writeResp.artifactID)
	verifyForbiddenPythonAPI(t, ts1.URL, workerB.ID, writeResp.executionID, writeResp.artifactID)
	verifySingleAuthorizedActivity(t, ts1.URL, workerA.ID, workerAResp, "worker_a.txt", "W")
	verifyForbiddenPythonAPI(t, ts1.URL, workerB.ID, workerAResp.executionID, workerAResp.artifactID)

	// 4. Close the server/app completely and reopen a fresh app.Build instance
	// against the exact same on-disk cfgDir and dbPath.
	ts1.Close()
	testutil.FailErr(t, "close app1", app1.Close())

	app2 := buildApp()
	defer func() { _ = app2.Close() }()
	ts2 := httptest.NewServer(app2.Server)
	defer ts2.Close()

	// 5. Execute a BRAND NEW Python call #2 AFTER reopen before reading both
	// activities: assert durable unique ExecutionIDs (no py-exec-1 collision!)
	// and verify BOTH call #1 and call #2 read back with their distinct diffs
	// and retained outputs.
	writeResp2 := runPythonCommand(t, app2, `open("out2.txt", "w").write("reopened-call-2\n"); print("S" * 80000)`, mkTCFor(app2, &ownerSess, ownerSess.ID, "call-api-write-2"))
	if !writeResp2.clean || writeResp2.artifactID == "" {
		t.Fatalf("missing completed stage or retained stdout: %+v", writeResp2)
	}
	if writeResp2.executionID == writeResp.executionID {
		t.Fatalf("post-reopen ExecutionID collided with pre-reopen ExecutionID %q", writeResp.executionID)
	}

	verifyAuthorizedPythonAPI(t, ts2.URL, proj.ID, ownerSess.ID, writeResp, denyResp, "out.txt", "hello-api-published", "R")
	verifySingleAuthorizedActivity(t, ts2.URL, ownerSess.ID, writeResp2, "out2.txt", "S")
	verifySingleAuthorizedActivity(t, ts2.URL, workerA.ID, workerAResp, "worker_a.txt", "W")
	verifyForbiddenPythonAPI(t, ts2.URL, otherSess.ID, writeResp.executionID, writeResp.artifactID)
	verifyForbiddenPythonAPI(t, ts2.URL, otherSess.ID, writeResp2.executionID, writeResp2.artifactID)
	verifyForbiddenPythonAPI(t, ts2.URL, workerB.ID, workerAResp.executionID, workerAResp.artifactID)

	// 6. Admission-store corruption must propagate as 500 Internal Server Error
	// (NEVER silently returning an incomplete 200 OK receipt).
	admPath := filepath.Join(cfgDir, "portable-python", "receipts", "admissions.jsonl")
	f, err := os.OpenFile(admPath, os.O_WRONLY|os.O_APPEND, 0o600)
	testutil.FailErr(t, "open admissions.jsonl for corruption test", err)
	_, wErr := f.WriteString("{corrupt-admission-json\n")
	testutil.FailErr(t, "append corrupt admission line", wErr)
	testutil.FailErr(t, "close corrupted admissions.jsonl", f.Close())

	corruptStatus, corruptBody := doAuthedHTTP(t, http.MethodGet, ts2.URL+"/v1/sessions/"+ownerSess.ID+"/program-receipts/"+writeResp.executionID, nil)
	if corruptStatus != http.StatusInternalServerError {
		t.Fatalf("corrupted admissions.jsonl status = %d, want 500 (body=%s)", corruptStatus, string(corruptBody))
	}
}

func verifySingleAuthorizedActivity(
	t *testing.T,
	baseURL, sessionID string,
	resp pythonActivity,
	expectedFile, expectedChar string,
) {
	t.Helper()
	status, body := doAuthedHTTP(t, http.MethodGet, baseURL+"/v1/sessions/"+sessionID+"/program-receipts/"+resp.executionID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET python activity %s for session %s status = %d, want 200 (body=%s)", resp.executionID, sessionID, status, string(body))
	}
	var page wire.CommandProgramReceiptPage
	testutil.FailErr(t, "decode program receipt page", json.Unmarshal(body, &page))
	if page.Program.ID != resp.executionID || page.Program.State != "completed" {
		t.Fatalf("unexpected program header: %+v", page.Program)
	}
	sawPub := false
	for _, act := range page.Activities {
		if act.Group == "workspace_write" && act.Label == string(pythonevidence.AttributionPythonWorkspacePublication) && act.Subject == expectedFile {
			sawPub = true
		}
	}
	if !sawPub {
		t.Fatalf("expected workspace_write publication activity for %s, got %+v", expectedFile, page.Activities)
	}
	if len(page.Executions) == 0 {
		t.Fatalf("expected persisted admission executions on activity page %s", resp.executionID)
	}

	status, retained := doAuthedHTTP(t, http.MethodGet, baseURL+"/v1/sessions/"+sessionID+"/artifacts/"+resp.artifactID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET retained artifact %s for session %s status = %d, want 200 (body=%s)", resp.artifactID, sessionID, status, string(retained))
	}
	if len(retained) < 80000 || !strings.Contains(string(retained), strings.Repeat(expectedChar, 1024)) {
		t.Fatalf("retained artifact bytes = %d, want >= 80000 %s's", len(retained), expectedChar)
	}
}

func verifyAuthorizedPythonAPI(
	t *testing.T,
	baseURL, projectID, sessionID string,
	writeResp, denyResp pythonActivity,
	expectedFile, expectedContent, expectedChar string,
) {
	t.Helper()
	verifySingleAuthorizedActivity(t, baseURL, sessionID, writeResp, expectedFile, expectedChar)

	// Den activity receipt for denied execution: RefusedChildren.
	status, body := doAuthedHTTP(t, http.MethodGet, baseURL+"/v1/sessions/"+sessionID+"/program-receipts/"+denyResp.executionID, nil)
	if status != http.StatusOK {
		t.Fatalf("GET deny python activity status = %d, want 200 (body=%s)", status, string(body))
	}
	var denyPage wire.CommandProgramReceiptPage
	testutil.FailErr(t, "decode deny program receipt page", json.Unmarshal(body, &denyPage))
	sawRefusal := false
	for _, act := range denyPage.Activities {
		if act.Group == "refusal" && act.Label == string(pythonruntime.StopEffectNotAllowed) {
			sawRefusal = true
		}
	}
	if !sawRefusal {
		t.Fatalf("expected refusal activity on deny page, got %+v", denyPage.Activities)
	}

	// Published workspace file via real Files API (GET /v1/projects/{id}/source).
	status, srcBody := doAuthedHTTP(t, http.MethodGet, baseURL+"/v1/projects/"+projectID+"/source?path="+url.QueryEscape(expectedFile), nil)
	if status != http.StatusOK {
		t.Fatalf("GET project source %s status = %d, want 200 (body=%s)", expectedFile, status, string(srcBody))
	}
	if !strings.Contains(string(srcBody), expectedContent) {
		t.Fatalf("Files API response for %s missing published content %q: %s", expectedFile, expectedContent, string(srcBody))
	}
}

func verifyForbiddenPythonAPI(t *testing.T, baseURL, foreignSessionID, executionID, artifactID string) {
	t.Helper()

	status, body := doAuthedHTTP(t, http.MethodGet, baseURL+"/v1/sessions/"+foreignSessionID+"/program-receipts/"+executionID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("foreign session %s GET python activity status = %d, want 403 (body=%s)", foreignSessionID, status, string(body))
	}
	if strings.Contains(string(body), "out.txt") || strings.Contains(string(body), "python_workspace_publication") {
		t.Fatalf("foreign session %s activity response leaked data: %s", foreignSessionID, string(body))
	}

	status, body = doAuthedHTTP(t, http.MethodGet, baseURL+"/v1/sessions/"+foreignSessionID+"/artifacts/"+artifactID, nil)
	if status != http.StatusForbidden {
		t.Fatalf("foreign session %s GET retained artifact status = %d, want 403 (body=%s)", foreignSessionID, status, string(body))
	}
	if strings.Contains(string(body), strings.Repeat("R", 64)) {
		t.Fatalf("foreign session %s retained response leaked bytes", foreignSessionID)
	}
}

type pythonActivity struct {
	executionID, artifactID, stopCode string
	clean                             bool
}

func pythonCommandTurn(agent string) tools.InvocationTurn {
	turn := tools.InvocationTurn{TurnOfferedToolNames: []string{"command"}}
	if agent == toolcontract.CoordinatorProfileID {
		turn.TurnSurfaceID = toolcontract.SurfaceImplementInvestigate
	}
	return turn
}

func seedPythonProgress(t *testing.T, app *ServeApp, projectID, session string) {
	t.Helper()
	run, err := app.Workflows.Manager.Ambient.EnsureSessionWorkflow(t.Context(), session)
	testutil.FailErr(t, "bind session workflow", err)
	if run == nil {
		// The directly created child has no worker launch to establish its workflow.
		testdbseed.InsertWorkflowRun(t, app.DB, "run-"+session, session, projectID)
	}
	_, err = app.Boards.Progress.Apply(t.Context(), session, progress.Mutation{Replace: []progress.RowSpec{{Label: "Publish the Python fixture", State: progress.ProgressStatePending}}}, progress.ApplyOptions{})
	testutil.FailErr(t, "create progress for command publication", err)
}

func runPythonCommand(t *testing.T, app *ServeApp, code string, tc tools.ToolContext) pythonActivity {
	t.Helper()
	out := pycommandfixture.RunCode(t, app.ToolRegistry, app.Sessions.Invocations, code, tc)
	stage := out.PythonRuntimes[0]
	if stage.ReceiptID == "" || stage.ReceiptID != stage.ExecutionID {
		t.Fatalf("missing guest receipt for %s", stage.ExecutionID)
	}
	role := pythonevidence.RoleCoordinator
	if tc.Identity.RootSessionID != tc.Identity.SessionID {
		role = pythonevidence.RoleWorker
	}
	scope := pythonevidence.ViewerScope{Role: role, SessionID: tc.Identity.SessionID, Actor: tc.Identity.Agent, View: string(tc.Source.SourceWorkspaceKind)}
	artifacts, err := app.Commands.PortablePython().RetainedStore().ListByExecution(scope, stage.ExecutionID)
	testutil.FailErr(t, "list retained execution output", err)
	result := pythonActivity{executionID: stage.ExecutionID, clean: stage.CleanCompletion, stopCode: stage.StopCode}
	if len(artifacts) == 1 {
		result.artifactID = artifacts[0].ArtifactID
	}
	return result
}

func mustCreateProjectHTTP(t *testing.T, baseURL, wsDir string) wire.Project {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"roots": []map[string]any{{"path": wsDir}},
	})
	testutil.FailErr(t, "marshal create project", err)
	status, body := doAuthedHTTP(t, http.MethodPost, baseURL+"/v1/projects", payload)
	if status != http.StatusCreated {
		t.Fatalf("POST /v1/projects status = %d, want 201 (body=%s)", status, string(body))
	}
	var proj wire.Project
	testutil.FailErr(t, "decode created project", json.Unmarshal(body, &proj))
	return proj
}

// stagePythonFixtureWritePaths grants the coordinator only the additional
// fixture paths this test publishes through the production write boundary.
func useStagedPythonImageInTestApp(t *testing.T) {
	t.Helper()
	engineRoot := strings.TrimSpace(os.Getenv(configlayout.EnvEngineRoot))
	if engineRoot == "" || !isRegularFile(filepath.Join(engineRoot, "portable-python", "image", "image-manifest.json")) {
		image := strings.TrimSpace(os.Getenv(portablepython.EnvImageDir))
		if image == "" {
			t.Skip("neither staged LYCAON_ENGINE_ROOT nor PW_PORTABLE_PYTHON_IMAGE_DIR is set")
		}
		engineRoot = t.TempDir()
		installedImage := filepath.Join(engineRoot, "portable-python", "image")
		// Image verification walks the installed directory without following symlinks.
		testutil.FailErr(t, "copy the staged portable Python image", os.CopyFS(installedImage, os.DirFS(image)))
		t.Setenv(configlayout.EnvEngineRoot, engineRoot)
	}
	t.Setenv(portablepython.EnvImageDir, "")
}

func stagePythonFixtureWritePaths(t *testing.T, paths ...string) {
	t.Helper()
	data, err := config.Read(config.PathScopes)
	testutil.FailErr(t, "read path scope catalog", err)
	var registry struct {
		Scopes map[string]map[string]any `json:"scopes" yaml:"scopes"`
	}
	testutil.FailErr(t, "decode path scope catalog", config.DecodeYAML(data, &registry))
	scope := registry.Scopes["coordinator_orchestration"]
	allowed, ok := scope["write"].([]any)
	if !ok {
		t.Fatal("missing coordinator fixture write scope")
	}
	for _, path := range paths {
		allowed = append(allowed, path)
	}
	scope["write"] = allowed
	policy, err := json.Marshal(registry)
	testutil.FailErr(t, "encode fixture path scopes", err)
	configtest.Overlay(t, map[config.Rel]string{config.PathScopes: string(policy)})
}

func mustCreateBuildSessionHTTP(t *testing.T, baseURL, projectID string) wire.Session {
	t.Helper()
	mode := wire.SessionModeAgent
	payload, err := json.Marshal(wire.CreateSessionRequest{
		ProjectID: projectID,
		Posture:   wire.SessionPostureBuild,
		Mode:      &mode,
	})
	testutil.FailErr(t, "marshal create session", err)
	status, body := doAuthedHTTP(t, http.MethodPost, baseURL+"/v1/sessions", payload)
	if status != http.StatusCreated && status != http.StatusAccepted {
		t.Fatalf("POST /v1/sessions status = %d, want 201 or 202 (body=%s)", status, string(body))
	}
	var sess wire.Session
	testutil.FailErr(t, "decode created session", json.Unmarshal(body, &sess))
	if sess.Posture != wire.SessionPostureBuild || sess.Mode != mode {
		t.Fatalf("created session posture=%q mode=%q, want Build posture and Agent mode", sess.Posture, sess.Mode)
	}
	return sess
}

func doAuthedHTTP(t *testing.T, method, targetURL string, body []byte) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, targetURL, reader)
	testutil.FailErr(t, "new http request", err)
	req.Header.Set("Authorization", "Bearer py-api-reopen-token")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	testutil.FailErr(t, "do http request "+targetURL, err)
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	testutil.FailErr(t, "read response body", err)
	return resp.StatusCode, out
}

func isRegularFile(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}
