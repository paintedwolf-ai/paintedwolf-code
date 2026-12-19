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
		toolStep("", call("write-denied", "edit", map[string]any{"path": "out.txt", "old_string": "before", "new_string": "x"})),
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
	seenRejection := false
	for _, message := range messages {
		if result := message.ToolResult; result != nil && result.ToolCallID == "write-denied" {
			if result.Tool != "edit" || result.Outcome != wire.ToolResultOutcomeRejected || !slices.Contains(result.Codes, "PROJECT_DENY_WRITE") {
				t.Fatalf("project-denied write result = %+v", result)
			}
			seenRejection = true
		}
	}
	if !seenRejection {
		t.Fatal("project-denied write has no structured rejection")
	}
	if _, err := os.Stat(filepath.Join(projectDir, "out.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied write reached filesystem: %v", err)
	}
}

func TestProjectRuleBlocksNativeCommandWriteInProductionWiring(t *testing.T) {
	mock := newScriptedLLM().
		on("project_rule_native_write",
			toolStep("", call("write-denied", "command", map[string]any{"command": "printf x > out.txt"})),
			textStep("The project rule blocked the native write."),
		).
		on("project_rule_native_read",
			toolStep("", call("read-allowed", "command", map[string]any{"command": "cat existing.txt"})),
			textStep("Read completed."),
		)
	recording := llmtest.NewRecordingClient(mock)
	h := wiring.BuildForTest(t, wiring.WithLLMClient(recording))
	srv := h.Server
	projectDir := t.TempDir()
	testutil.FailErr(t, "seed existing file", os.WriteFile(filepath.Join(projectDir, "existing.txt"), []byte("hello\n"), 0o644))
	rulesDir := filepath.Join(projectDir, settingsoverlay.DirName(), "rules")
	testutil.FailErr(t, "create rules directory", os.MkdirAll(rulesDir, 0o755))
	testutil.FailErr(t, "write project rules", os.WriteFile(filepath.Join(rulesDir, "rules.yaml"), []byte(`
rules:
  - when: tool_is_write
    code: PROJECT_DENY_WRITE
    message: blocked
`), 0o644))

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
		Scope:           &wire.TaskScope{Mode: wire.TaskScopeModeWrite},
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
	workerCtx := workercontext.WithJob(ctx, jobID)
	if _, err := h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_native_write]] attempt project write"); err != nil {
		testutil.FailErr(t, "prompt denied native write", err)
	}
	messages, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read denied tool result", err)
	seenRejection := false
	for _, message := range messages {
		if result := message.ToolResult; result != nil && result.ToolCallID == "write-denied" {
			if result.Tool != "command" || result.Outcome != wire.ToolResultOutcomeRejected || !slices.Contains(result.Codes, "PROJECT_DENY_WRITE") {
				t.Fatalf("project-denied native write result = %+v", result)
			}
			seenRejection = true
		}
	}
	if !seenRejection {
		t.Fatal("project-denied native write has no structured rejection")
	}
	if _, err := os.Stat(filepath.Join(projectDir, "out.txt")); !os.IsNotExist(err) {
		t.Fatalf("denied native write reached filesystem: %v", err)
	}

	// Read-only native command operations remain allowed under when: tool_is_write.
	if _, err := h.Sessions.Manager.Submissions.Prompt(workerCtx, child.ID, "[[scn:project_rule_native_read]] read existing file"); err != nil {
		testutil.FailErr(t, "prompt allowed native read", err)
	}
	messages, err = h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), child.ID)
	testutil.FailErr(t, "read allowed tool result", err)
	seenRead := false
	for _, message := range messages {
		if result := message.ToolResult; result != nil && result.ToolCallID == "read-allowed" {
			if result.Tool != "command" || result.Outcome == wire.ToolResultOutcomeRejected || slices.Contains(result.Codes, "PROJECT_DENY_WRITE") {
				t.Fatalf("read-only native command unexpectedly rejected = %+v", result)
			}
			seenRead = true
		}
	}
	if !seenRead {
		t.Fatal("allowed native read has no tool result")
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
