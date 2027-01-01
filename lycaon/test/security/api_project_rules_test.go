package security

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestProjectRuleBlocksToolInProductionWiring(t *testing.T) {
	mock := newScriptedLLM().on("project_rule_write",
		toolStep("", call("write-denied", "command", map[string]any{"command": "printf x > out.txt"}),
			call("download-denied", "capture_page", map[string]any{"project_dir": ".", "download_dir": "."})),
		textStep("The project rule blocked the write."),
	)
	// Nobody is asked, so the project rule alone decides.
	configtest.Overlay(t, map[config.Rel]string{config.SecurityApprovals: "never_ask: true\nrules: []\n"})
	h := wiring.BuildForTest(t, wiring.WithLLMClient(mock))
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

	session := CreateSessionForProjectHTTP(t, srv, p.ID, wire.SessionPostureBuild)
	h.SeedProgress(t, t.Context(), session.ID)
	_, err := h.Sessions.Manager.Submissions.Prompt(h.OwnerCtx(t, t.Context()), session.ID, "[[scn:project_rule_write]] attempt project write")
	testutil.FailErr(t, "prompt denied write", err)
	messages, err := h.Sessions.Manager.Runner.Transcript.GetMessages(t.Context(), session.ID)
	testutil.FailErr(t, "read denied tool result", err)
	denied := map[string]string{"write-denied": "command", "download-denied": "capture_page"}
	for _, message := range messages {
		result := message.ToolResult
		if result == nil || denied[result.ToolCallID] == "" {
			continue
		}
		if result.Tool != denied[result.ToolCallID] || result.Outcome != wire.ToolResultOutcomeRejected || !slices.Contains(result.Codes, policycode.ApprovalRuleDenied.String()) {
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
