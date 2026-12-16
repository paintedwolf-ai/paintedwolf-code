package workflowadmin_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	def "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestWorkflowActionsReturnTheirOwnContinuation(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
	h.RegisterManifest(def.Manifest{ID: "clarification", Version: "1.0.0", Request: &def.ManifestRequest{Cadence: def.RequestCadenceOnce, Question: "What should we decide?"}, PhaseDefs: []def.PhaseDef{
		{ID: "clarify", CompleteWhen: "user_feedback_received:clarify", AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "confirm",
			OnEnter: def.PhaseOnEnter{RequestUserFeedback: &def.UserFeedbackPrompt{Prompt: "Which database?"}}},
		{ID: "confirm", CompleteWhen: "user_decision:confirm,yes", AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
			OnEnter: def.PhaseOnEnter{RequestUserFeedback: &def.UserFeedbackPrompt{Prompt: "Proceed?", ResponseType: wire.FeedbackResponseSingleChoice, Options: []string{"yes", "no"}}}},
		{ID: "done", Terminal: true},
	}})
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, h.ProjectDir(t, "project"))
	testutil.FailErr(t, "create session", err)
	ctx := h.OwnerCtx(t, t.Context())
	router := workflowRouter(h.Server.Admin.Workflow)
	post := func(path, body string, status int) wire.WorkflowRun {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return decodeOK[wire.WorkflowRun](t, rec, status)
	}
	outcomes := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID)
	seen := map[string]bool{}
	check := func(run wire.WorkflowRun, kind wire.ContinuationAction, states ...wire.ContinuationState) {
		t.Helper()
		action, err := outcomes.Actions.Await(ctx, run.ContinuationID)
		testutil.FailErr(t, "await "+string(kind), err)
		if seen[action.ContinuationID] || action.Action != kind || !slices.Contains(states, action.State) || action.SessionID != sess.ID {
			t.Fatalf("%s: %+v", kind, action)
		}
		switch action.State {
		case wire.ContinuationStateHeld:
			if action.Reason != wire.ContinuationReasonPendingUserInput && action.Reason != wire.ContinuationReasonHostObligationHeld {
				t.Fatalf("unexpected hold: %+v", action)
			}
		case wire.ContinuationStateContinued:
			if action.TurnID == "" {
				t.Fatal("continued without an admitted turn")
			}
			h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
		case wire.ContinuationStateFinished:
			if action.Reason != wire.ContinuationReasonWorkflowCompleted {
				t.Fatalf("unexpected end: %+v", action)
			}
		case wire.ContinuationStateFailed, wire.ContinuationStateNotContinued, wire.ContinuationStatePending:
			t.Fatalf("unexpected continuation: %+v", action)
		}
		seen[action.ContinuationID] = true
	}
	run := post("/v1/sessions/"+sess.ID+"/workflow-runs", fmt.Sprintf(`{"workflow_id":"clarification","workflow_version":"1.0.0","operation_id":%q,"request":"Choose a database"}`, uuid.NewString()), http.StatusCreated)
	check(run, wire.ContinuationActionWorkflowStart, wire.ContinuationStateHeld)
	path := "/v1/workflow-runs/" + run.ID
	run = post(path+"/pause", fmt.Sprintf(`{"expected_revision":%d}`, run.Revision), http.StatusOK)
	run = post(path+"/resume", fmt.Sprintf(`{"expected_revision":%d}`, run.Revision), http.StatusOK)
	check(run, wire.ContinuationActionWorkflowResume, wire.ContinuationStateHeld)
	run = post(path+"/feedback/clarify", fmt.Sprintf(`{"response":"SQLite","expected_revision":%d}`, run.Revision), http.StatusOK)
	check(run, wire.ContinuationActionFeedback, wire.ContinuationStateHeld, wire.ContinuationStateContinued)
	run = post(path+"/decisions/confirm", fmt.Sprintf(`{"choice":"yes","expected_revision":%d}`, run.Revision), http.StatusOK)
	check(run, wire.ContinuationActionFeedback, wire.ContinuationStateFinished)
	if run.Status != wire.WorkflowRunStatusComplete {
		t.Fatalf("terminal decision returned workflow status %s", run.Status)
	}
	for _, wake := range outcomes.Wakes.Snapshot() {
		if wake.ContinuationID == run.ContinuationID {
			t.Fatalf("terminal decision attempted to wake the coordinator: %+v", wake)
		}
	}
}
