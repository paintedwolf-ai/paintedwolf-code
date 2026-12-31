package workflows

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// The first request after a person answered a question of the workflow carries
// the question and the whole answer, for every way a workflow can ask.
func TestAnswerToAWorkflowReachesTheNextModelRequest(t *testing.T) {
	const comment = "only until the harbour migration"
	ask := func(form api.FeedbackResponseType, options ...string) workflowdef.PhaseDef {
		gate := "user_decision_received:ask"
		if form == api.FeedbackResponseText {
			gate = "user_feedback_received:ask"
		}
		return workflowdef.PhaseDef{CompleteWhen: gate, OnEnter: workflowdef.PhaseOnEnter{RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
			Prompt: "Which ring gets the lantern build?", ResponseType: form, Options: options,
		}}}
	}
	for name, cell := range map[string]struct {
		request  *workflowdef.ManifestRequest
		phase    workflowdef.PhaseDef
		question string
		answer   []string
	}{
		"text":            {nil, ask(api.FeedbackResponseText), "Which ring gets the lantern build?", []string{"the copper ring"}},
		"single choice":   {nil, ask(api.FeedbackResponseSingleChoice, "copper ring", "silver ring"), "Which ring gets the lantern build?", []string{"copper ring"}},
		"multiple choice": {nil, ask(api.FeedbackResponseMultiChoice, "copper ring", "silver ring", "amber ring"), "Which ring gets the lantern build?", []string{"copper ring", "amber ring"}},
		"intake": {nil, workflowdef.PhaseDef{Intake: []string{"breaking_change"}, CompleteWhen: "user_decision_received:breaking_change"},
			"Will this change break existing behavior or APIs?", []string{"compatible"}},
		"request": {&workflowdef.ManifestRequest{Cadence: workflowdef.RequestCadenceOnce, Question: "What are we shipping?"},
			workflowdef.PhaseDef{CompleteWhen: "research_satisfied"}, "", []string{"the copper ring"}},
	} {
		t.Run(name, func(t *testing.T) {
			recorder := llmtest.NewRecordingClient(llmtest.NewKickDrivenMock(llmtest.KickDrivenConfig{
				Fallback: func(context.Context, llmtest.Snapshot) modelcall.Completion {
					return modelcall.Completion{Content: wiring.MockCoordinatorCloseoutMarkdown("Noted.", "")}
				},
			}))
			h := wiring.BuildForTest(t, wiring.WithLLMClient(recorder))
			h.Start(t)
			phase := cell.phase
			phase.ID, phase.ActivityLabel, phase.Next, phase.AdvanceWhenGateMet = "ask", "Asking", "work", api.AdvanceWhenGateMetAuto
			h.RegisterManifest(workflowdef.FinalizeManifest(workflowdef.Manifest{
				ID: "asks-first", Version: "1.0.0", Request: cell.request,
				PhaseDefs: []workflowdef.PhaseDef{
					phase,
					{ID: "work", ActivityLabel: "Working", CompleteWhen: "orchestration_complete", Next: "done"},
					{ID: "done", ActivityLabel: "Done", Terminal: true},
				},
			}))
			ctx := h.OwnerCtx(t, t.Context())
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, t.TempDir())
			testutil.FailErr(t, "create session", err)
			startReq := api.StartWorkflowRunRequest{WorkflowID: "asks-first", WorkflowVersion: "1.0.0"}
			if cell.request == nil {
				testutil.FailErr(t, "seed user request", h.Store.Transcript.AppendMessages(ctx, sess.ID, api.Message{
					ID: uuid.NewString(), Role: api.MessageRoleUser, Visibility: api.MessageVisibilityTranscript, Content: "Prepare the lantern build.",
				}))
			}
			run, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, startReq)
			testutil.FailErr(t, "start workflow", err)
			wiring.WaitForSessionIdleGate(t, h, ctx, sess.ID)
			run, err = h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
			testutil.FailErr(t, "load run", err)
			ui, err := h.Workflows.Manager.Presentation.ComputeRunUI(ctx, run)
			testutil.FailErr(t, "read pending question", err)
			if ui.PendingFeedback == nil {
				t.Fatal("the workflow asks nothing")
			}

			prior := len(recorder.AllRequests())
			path := fmt.Sprintf("/v1/workflow-runs/%s/decisions/%s", run.ID, ui.PendingFeedback.PhaseID)
			var answer any = api.ResolveWorkflowDecisionRequest{Choices: cell.answer, Comment: comment, ExpectedRevision: run.Revision}
			if ui.PendingFeedback.ResponseType == api.FeedbackResponseText {
				path = fmt.Sprintf("/v1/workflow-runs/%s/feedback/%s", run.ID, ui.PendingFeedback.PhaseID)
				answer = api.ResolveUserFeedbackRequest{Response: cell.answer[0] + ", " + comment, ExpectedRevision: run.Revision}
			}
			body, err := json.Marshal(answer)
			testutil.FailErr(t, "encode answer", err)
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+h.APIToken)
			req.Header.Set("Content-Type", "application/json")
			out := httptest.NewRecorder()
			h.Server.ServeHTTP(out, req)
			if out.Code != http.StatusOK {
				t.Fatalf("answer returned %d: %s", out.Code, out.Body.String())
			}

			waitCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			defer cancel()
			if _, err = recorder.AwaitRequest(waitCtx, prior); err != nil {
				wakes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Wakes.Snapshot()
				t.Fatalf("await next model request: %v; wakes=%+v", err, wakes)
			}
			wiring.WaitForSessionIdleGate(t, h, waitCtx, sess.ID)
			parts := append([]string{comment}, cell.answer...)
			if cell.question != "" {
				parts = append([]string{cell.question}, parts...)
			}
			var read strings.Builder
			for i, request := range recorder.AllRequests()[prior:] {
				var text strings.Builder
				for _, message := range request.Messages {
					text.WriteString(message.Content + "\n")
				}
				if !slices.ContainsFunc(parts, func(part string) bool { return !strings.Contains(text.String(), part) }) {
					return
				}
				fmt.Fprintf(&read, "request %d:\n%s\n", i, text.String())
			}
			t.Fatalf("no request after the answer holds %q\n%s", parts, read.String())
		})
	}
}
