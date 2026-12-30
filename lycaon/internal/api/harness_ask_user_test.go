package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHarnessAskUserRetainsOriginalQuestionArguments(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	srv := newTestServer(t)
	ctrl := srv.Routes.HarnessControl
	dir := t.TempDir()
	project := createProjectForTest(t, srv, dir)
	for _, rt := range []string{"text", "single_choice", "secret"} {
		t.Run(rt, func(t *testing.T) {
			ctx := t.Context()
			sess, err := ctrl.sessionStore.Create(ctx, wire.CreateSessionRequest{}, project.ID)
			testutil.FailErr(t, "create fixture session", err)
			now := time.Now().UTC()
			run := &wire.WorkflowRun{
				ID: uuid.NewString(), SessionID: sess.ID, ProjectID: project.ID, WorkflowID: "implement", WorkflowVersion: "1.0.0",
				Status: wire.WorkflowRunStatusRunning, CurrentPhase: "work", CreatedAt: now, UpdatedAt: now,
			}
			testutil.FailErr(t, "activate fixture workflow", runstatetest.Start(ctx, ctrl.Workflow.Store, run, dir, nil))
			args := map[string]any{"session_id": sess.ID, "prompt": "Provide input", "response_type": rt}
			wantArgs := map[string]any{"prompt": "Provide input", "artifacts": []any{}}
			switch rt {
			case "text":
				args["purpose"], wantArgs["purpose"] = "clarify", "clarify"
			case "single_choice":
				args["options"] = []string{"First", "Second"}
			case "secret":
				secret := map[string]any{"name": "Key", "purpose": "Sign in", "scope": "chat"}
				args["secret"], wantArgs["secret"], wantArgs["response_type"] = secret, secret, rt
			}
			data, err := json.Marshal(args)
			testutil.FailErr(t, "encode fixture request", err)
			req := newAuthedRequest(http.MethodPost, "/harness/ask_user", bytes.NewReader(data))
			req.Header.Set("Authorization", "Bearer "+TestAPIToken)
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != http.StatusOK {
				t.Fatalf("ask route status=%d body=%s", w.Code, w.Body.String())
			}
			var opened struct {
				ToolCallID   string `json:"tool_call_id"`
				ResponseType string `json:"response_type"`
			}
			testutil.FailErr(t, "decode opened question", json.Unmarshal(w.Body.Bytes(), &opened))
			if opened.ToolCallID == "" || opened.ResponseType != rt {
				t.Fatalf("opened question = %+v", opened)
			}
			msgs, err := ctrl.transcriptStore.GetMessages(ctx, sess.ID)
			testutil.FailErr(t, "read original question", err)
			for _, msg := range msgs {
				for _, call := range msg.ToolCalls {
					if call.Name == "ask_user" && call.ID == opened.ToolCallID {
						if !reflect.DeepEqual(call.Args, wantArgs) {
							t.Fatalf("stored arguments = %#v, want %#v", call.Args, wantArgs)
						}
						return
					}
				}
			}
			t.Fatal("original ask_user tool call missing")
		})
	}
}
