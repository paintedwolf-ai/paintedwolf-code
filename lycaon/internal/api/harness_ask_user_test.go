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
			testutil.FailErr(t, "activate fixture workflow", ctrl.Workflow.Store.State.CreateState(ctx, run, dir, nil))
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

func TestHarnessAskUserLastResponseReadsStoredDecision(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	srv := newTestServer(t)
	ctrl := srv.Routes.HarnessControl
	project := createProjectForTest(t, srv, t.TempDir())
	ctx := t.Context()
	sess, err := ctrl.sessionStore.Create(ctx, wire.CreateSessionRequest{}, project.ID)
	testutil.FailErr(t, "create fixture session", err)

	testutil.FailErr(t, "append person decision", ctrl.transcriptStore.AppendMessages(ctx, sess.ID, wire.Message{
		ID: uuid.NewString(), Role: wire.MessageRoleUser, Kind: wire.MessageKindPersonDecision,
		Origin: wire.MessageOriginHost, Authority: wire.ContentAuthorityNone, TrustTier: wire.ContentTrustTierTrusted,
		Visibility: wire.MessageVisibilityInternal,
		Content:    `{"status":"answered","phase_id":"clarify","response":"Proceed","response_type":"text","resolved_by":"user"}`,
		CreatedAt:  time.Now().UTC(),
	}))

	req := newAuthedRequest(http.MethodGet, "/harness/ask_user/last_response?session_id="+sess.ID, nil)
	req.Header.Set("Authorization", "Bearer "+TestAPIToken)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("last_response status=%d body=%s", w.Code, w.Body.String())
	}
	var got struct {
		Present  bool   `json:"present"`
		Source   string `json:"source"`
		PhaseID  string `json:"phase_id"`
		Response string `json:"response"`
	}
	testutil.FailErr(t, "decode last_response", json.Unmarshal(w.Body.Bytes(), &got))
	if !got.Present || got.Source != "person_decision" || got.PhaseID != "clarify" || got.Response != "Proceed" {
		t.Fatalf("last_response = %+v", got)
	}
}
