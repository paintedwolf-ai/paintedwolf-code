package wiring

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSecureQuestionTextFeedbackReachesNextModelRequest(t *testing.T) {
	const toolID = "ask-disposable-password"
	const answer = "Please create a new disposable password."
	var calls atomic.Int32
	mock := llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
		Fallback: func(context.Context, llmtest.Snapshot) modelcall.Completion {
			if calls.Add(1) == 1 {
				return modelcall.Completion{ToolCalls: []api.ToolCall{{
					ID: toolID, Name: "ask_user", Args: map[string]any{
						"prompt": "Provide the password", "response_type": "secret",
						"secret": map[string]any{"name": "Password", "scope": "chat", "purpose": "Sign in"},
					},
				}}}
			}
			return modelcall.Completion{Content: MockCoordinatorCloseoutMarkdown("Received the request.", "")}
		},
	})
	recorder := llmtest.NewRecordingClient(mock)
	h := BuildForTest(t, WithLLMClient(recorder))
	ctx := h.OwnerCtx(t, t.Context())
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, t.TempDir())
	testutil.FailErr(t, "create session", err)
	AttachDefaultAmbient(t, h, ctx, sess.ID)
	_, err = h.Sessions.Manager.Submissions.Prompt(ctx, sess.ID, "Help set up an account.")
	testutil.FailErr(t, "start ordinary coordinator turn", err)
	run, err := h.Workflows.Manager.Store.Runs.ActiveBySession(ctx, sess.ID)
	testutil.FailErr(t, "load active workflow", err)
	ui, err := h.Workflows.Manager.Presentation.ComputeRunUI(ctx, run)
	testutil.FailErr(t, "read pending question", err)
	if ui.PendingFeedback == nil || ui.PendingFeedback.ResponseType != "secret" {
		t.Fatal("secure question did not park the coordinator")
	}
	prior := len(recorder.AllRequests())
	body, err := json.Marshal(api.ResolveUserFeedbackRequest{Response: answer, ExpectedRevision: run.Revision})
	testutil.FailErr(t, "encode ordinary answer", err)
	path := "/v1/workflow-runs/" + run.ID + "/feedback/" + ui.PendingFeedback.PhaseID
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.APIToken)
	req.Header.Set("Content-Type", "application/json")
	out := httptest.NewRecorder()
	h.Server.ServeHTTP(out, req)
	if out.Code != http.StatusOK {
		t.Fatalf("ordinary feedback returned %d: %s", out.Code, out.Body.String())
	}
	next, err := recorder.AwaitRequest(ctx, prior)
	testutil.FailErr(t, "await resumed model request", err)
	assertModelTextFeedback(t, next, toolID, answer)
	var secrets, versions, deliveries, reveals int
	err = h.Store.DB().QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM managed_secrets), (SELECT count(*) FROM managed_secret_versions),
		(SELECT count(*) FROM managed_secret_uses), (SELECT count(*) FROM managed_secret_reveals)`).Scan(&secrets, &versions, &deliveries, &reveals)
	testutil.FailErr(t, "read secret history and delivery counts", err)
	if secrets != 0 || versions != 0 || deliveries != 0 || reveals != 0 {
		t.Fatalf("ordinary feedback created secret records: %d, %d, %d, %d", secrets, versions, deliveries, reveals)
	}
}

func assertModelTextFeedback(t *testing.T, req modelcall.CompletionRequest, toolID, answer string) {
	t.Helper()
	for _, msg := range req.Messages {
		if result := msg.ToolResult; result != nil && result.ToolCallID == toolID {
			var body workflowinputs.AskUserAnswerBody
			testutil.FailErr(t, "decode resumed ask result", json.Unmarshal([]byte(result.Content), &body))
			if result.Tool != "ask_user" || body.Status != "answered" || body.ResponseType != "text" || body.Response != answer || body.OffMenu {
				t.Fatal("next model request did not receive the ordinary typed answer")
			}
			return
		}
	}
	t.Fatal("next model request did not contain the original ask result")
}
