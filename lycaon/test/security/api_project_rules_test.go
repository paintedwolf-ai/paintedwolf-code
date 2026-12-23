package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/worker"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestProjectRuleBlocksToolInProductionWiring(t *testing.T) {
	mock := newScriptedLLM().on("project_rule_write",
		toolStep("", call("write-denied", "edit", map[string]any{"path": "out.txt", "old_string": "before", "new_string": "x"}),
			call("download-denied", "capture_page", map[string]any{"project_dir": ".", "download_dir": "."})),
		textStep("The project rule blocked the write."),
	)
	recording := llmtest.NewRecordingClient(mock)
	h := wiring.BuildForTest(t, wiring.WithLLMClient(recording))
	srv := h.Server
	projectDir := t.TempDir()
	rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
	testutil.FailErr(t, "create rules directory", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rules", os.WriteFile(filepath.Join(rulesDir, "rules.yaml"), []byte(`
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: blocked
`), 0o644))
	// Without the rule both calls need no person, so the rule alone decides here.
	testutil.FailErr(t, "write approvals", os.WriteFile(filepath.Join(projectDir, settingsoverlay.DirName(), "approvals.yaml"), []byte("rules:\n  - category: tool\n    pattern: edit\n    effect: allow\n  - category: tool\n    pattern: capture_page\n    effect: allow\n"), 0o600))

	openBody := `{"roots":[{"path":"` + projectDir + `"}]}`
	req := AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(openBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body = %s", w.Code, w.Body.String())
	}
	var p wire.Project
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}

	ctx := context.Background()
	parent := CreateSessionForProjectHTTP(t, srv, p.ID, wire.SessionPostureBuild)
	task := wire.WorkerTask{
		ParentSessionID: parent.ID,
		AgentType:       "implementer",
		Prompt:          "attempt project write",
		Brief:           "fixture",
		Status:          wire.WorkerStatusPending,
		SpawnReason:     wire.SpawnReasonHumanRequest,
	}
	testutil.FailErr(t, "enqueue defaults", worker.ApplyEnqueueDefaults(&task,
		project.ProjectScope{ProjectID: p.ID, WorkspacePath: projectDir}, worker.DefaultWorkersConfig()))
	jobID, err := h.Workers.Queue.Enqueue(ctx, task)
	testutil.FailErr(t, "enqueue worker job", err)
	child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, wire.SpawnChildRequest{
		AgentType:   "implementer",
		Prompt:      "attempt project write",
		WorkerJobID: jobID,
	})
	testutil.FailErr(t, "spawn implementer", err)
	testutil.FailErr(t, "link child", h.Workers.Queue.SetChildSessionID(ctx, jobID, child.ID))
	// A worker child's turn resolves its queued task from the bound job.
	workerCtx := workercontext.WithJob(ctx, jobID)
	if _, err := h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_write]] attempt project write"); err != nil {
		testutil.FailErr(t, "prompt denied write", err)
	}
	messages, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read denied tool result", err)
	for _, tool := range recording.LastRequest().Tools {
		if tool.Name == "edit" {
			t.Fatal("project-denied write was advertised to the implementer")
		}
	}
	denied := map[string]string{"write-denied": "edit", "download-denied": "capture_page"}
	for _, message := range messages {
		result := message.ToolResult
		if result == nil || denied[result.ToolCallID] == "" {
			continue
		}
		if result.Tool != denied[result.ToolCallID] || result.Outcome != wire.ToolResultOutcomeRejected || !slices.Contains(result.Codes, "PROJECT_DENY_WRITE") {
			t.Fatalf("project-denied write result = %+v", result)
		}
		delete(denied, result.ToolCallID)
	}
	if len(denied) != 0 {
		t.Fatalf("project-denied writes without a structured rejection: %v", denied)
	}
	if _, err := os.Stat(filepath.Join(projectDir, "out.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied write reached filesystem: %v", err)
	}
}

func TestSessionPreparationRejectsInvalidProjectRules(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	projectDir := t.TempDir()
	rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(rulesDir, "bad.yaml"), []byte(`rules: [{`), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}

	openBody := `{"roots":[{"path":"` + projectDir + `"}]}`
	req := AuthedRequest(t, http.MethodPost, "/v1/projects", strings.NewReader(openBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d body = %s", w.Code, w.Body.String())
	}
	var p wire.Project
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}

	req = AuthedRequest(t, http.MethodPost, "/v1/sessions", strings.NewReader(`{"project_id":"`+p.ID+`","posture":"build"}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		t.Fatalf("create session status = %d body = %s", w.Code, w.Body.String())
	}
	var sess wire.Session
	testutil.FailErr(t, "decode preparing session", json.Unmarshal(w.Body.Bytes(), &sess))
	testutil.WaitFor(t, "session preparation rejects the invalid project rules", func() bool {
		req = AuthedRequest(t, http.MethodGet, "/v1/sessions/"+sess.ID, nil)
		w = httptest.NewRecorder()
		srv.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("get preparing session status = %d body = %s", w.Code, w.Body.String())
		}
		testutil.FailErr(t, "decode prepared session", json.Unmarshal(w.Body.Bytes(), &sess))
		if sess.Status == wire.SessionStatusIdle {
			t.Fatal("invalid project rules were accepted during session preparation")
		}
		return sess.Status == wire.SessionStatusError
	})
}
