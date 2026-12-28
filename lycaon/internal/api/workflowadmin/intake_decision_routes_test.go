package workflowadmin_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
	def "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestIntakeDecisionRoutingAndCommentPreservation(t *testing.T) {
	setup := func(t *testing.T, manifest def.Manifest) (*wiring.Harness, string, *wire.WorkflowRun) {
		t.Helper()
		h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
		h.RegisterManifest(manifest)
		sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, h.ProjectDir(t, "project"))
		testutil.FailErr(t, "create session", err)
		ctx := h.OwnerCtx(t, t.Context())
		router := workflowRouter(h.Server.Admin.Workflow)
		startBody, err := json.Marshal(wire.StartWorkflowRunRequest{
			WorkflowID: manifest.ID, WorkflowVersion: manifest.Version, OperationID: uuid.NewString(),
		})
		testutil.FailErr(t, "marshal start", err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflow-runs", bytes.NewReader(startBody))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		run := decodeOK[wire.WorkflowRun](t, rec, http.StatusCreated)
		return h, sess.ID, &run
	}

	postDecision := func(t *testing.T, h *wiring.Harness, runID, phaseID string, reqBody wire.ResolveWorkflowDecisionRequest) (*httptest.ResponseRecorder, *wire.WorkflowRun) {
		t.Helper()
		ctx := h.OwnerCtx(t, t.Context())
		router := workflowRouter(h.Server.Admin.Workflow)
		body, err := json.Marshal(reqBody)
		testutil.FailErr(t, "marshal decision req", err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/workflow-runs/"+runID+"/decisions/"+phaseID, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			var out wire.WorkflowRun
			testutil.FailErr(t, "decode workflow run", json.Unmarshal(rec.Body.Bytes(), &out))
			return rec, &out
		}
		return rec, nil
	}

	postFeedback := func(t *testing.T, h *wiring.Harness, runID, phaseID string, reqBody wire.ResolveUserFeedbackRequest) (*httptest.ResponseRecorder, *wire.WorkflowRun) {
		t.Helper()
		ctx := h.OwnerCtx(t, t.Context())
		router := workflowRouter(h.Server.Admin.Workflow)
		body, err := json.Marshal(reqBody)
		testutil.FailErr(t, "marshal feedback req", err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/workflow-runs/"+runID+"/feedback/"+phaseID, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			var out wire.WorkflowRun
			testutil.FailErr(t, "decode workflow run", json.Unmarshal(rec.Body.Bytes(), &out))
			return rec, &out
		}
		return rec, nil
	}

	feedbackCards := func(t *testing.T, h *wiring.Harness, sessionID, runID string) []wire.Message {
		t.Helper()
		msgs, err := h.Store.Transcript.GetMessages(t.Context(), sessionID)
		testutil.FailErr(t, "GetMessages", err)
		var out []wire.Message
		for _, msg := range msgs {
			if msg.WorkflowRunID == runID && msg.WorkflowFeedback != nil {
				out = append(out, msg)
			}
		}
		return out
	}

	t.Run("intake preserves benign comment and redacts synthetic secret while rejecting stale revision", func(t *testing.T) {
		h, sessID, run := setup(t, def.Manifest{
			ID: "intake-comment-preserve", Version: "1.0.0",
			PhaseDefs: []def.PhaseDef{
				{
					ID: "clarify", Intake: []string{"change_size"},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:change_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				},
				{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
			},
		})
		runs := h.Server.Admin.Workflow.RunControl.Workflows.Store.Runs

		// Stale revision must be refused without mutating revision or pending state.
		staleRec, _ := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"medium"}, Comment: "stale attempt", ExpectedRevision: run.Revision + 99,
		})
		wantError(t, staleRec, wire.ApiErrorCodeWorkflowRevisionConflict)
		stillPending, err := runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "reload after stale", err)
		if stillPending.Revision != run.Revision || stillPending.CurrentPhase != "clarify" {
			t.Fatalf("stale revision mutated run: %+v", stillPending)
		}

		// Valid revision with benign note + synthetic secret-shaped assignment redacts raw secret.
		rawToken := "synthetic-secret-token-value-1234567890"
		rec, got := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices:          []string{"medium"},
			Comment:          `prefer minimal diff API_KEY="` + rawToken + `"`,
			ExpectedRevision: run.Revision,
		})
		if rec.Code != http.StatusOK || got == nil {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		reloaded, err := runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "reload", err)
		if reloaded.CurrentPhase != "done" || reloaded.Revision <= run.Revision {
			t.Fatalf("reloaded=%+v want phase=done revision>%d", reloaded, run.Revision)
		}
		vars, err := runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "vars", err)
		if gotIntake, _ := runstate.DotPathString(vars, "intake.change_size"); gotIntake != "medium" {
			t.Fatalf("intake.change_size=%q want medium", gotIntake)
		}
		ud, _ := vars["user_decision"].(map[string]any)
		entry, _ := ud["change_size"].(map[string]any)
		storedComment, _ := entry["comment"].(string)
		if !strings.Contains(storedComment, "prefer minimal diff") || strings.Contains(storedComment, rawToken) {
			t.Fatalf("stored comment=%q want benign note with raw secret redacted", storedComment)
		}
		cards := feedbackCards(t, h, sessID, run.ID)
		if len(cards) != 1 {
			t.Fatalf("want 1 card, got %d", len(cards))
		}
		ans := cards[0].WorkflowFeedback.Answer
		if !strings.HasPrefix(ans, "medium — ") || !strings.Contains(ans, "prefer minimal diff") || strings.Contains(ans, rawToken) {
			t.Fatalf("card answer=%q want composed sanitized answer", ans)
		}
	})

	t.Run("explicit choice phase control preserves comment identically", func(t *testing.T) {
		h, sessID, run := setup(t, def.Manifest{
			ID: "explicit-comment-control", Version: "1.0.0",
			PhaseDefs: []def.PhaseDef{
				{
					ID: "choose_size",
					OnEnter: def.PhaseOnEnter{
						RequestUserFeedback: &def.UserFeedbackPrompt{
							Prompt: "Pick size", ResponseType: wire.FeedbackResponseSingleChoice,
							Options: []string{"small", "medium", "large"},
						},
					},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:choose_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				},
				{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
			},
		})
		rec, _ := postDecision(t, h, run.ID, "choose_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"medium"}, Comment: "prefer minimal diff", ExpectedRevision: run.Revision,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		cards := feedbackCards(t, h, sessID, run.ID)
		if len(cards) != 1 || cards[0].WorkflowFeedback.Answer != "medium — prefer minimal diff" {
			t.Fatalf("explicit control cards=%+v", cards)
		}
	})

	t.Run("same-name current phase routes to intake and rejects invalid option", func(t *testing.T) {
		h, sessID, run := setup(t, def.Manifest{
			ID: "same-name-current-phase", Version: "1.0.0",
			PhaseDefs: []def.PhaseDef{
				{
					ID: "change_size", Intake: []string{"change_size"},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:change_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				},
				{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
			},
		})
		runs := h.Server.Admin.Workflow.RunControl.Workflows.Store.Runs

		badRec, _ := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"alpha"}, ExpectedRevision: run.Revision,
		})
		wantError(t, badRec, wire.ApiErrorCodeDecisionChoiceInvalid)

		rec, got := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"medium"}, Comment: "same-name note", ExpectedRevision: run.Revision,
		})
		if rec.Code != http.StatusOK || got == nil || got.CurrentPhase != "done" {
			t.Fatalf("status=%d run=%+v body=%s", rec.Code, got, rec.Body.String())
		}
		vars, err := runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "vars", err)
		if gotIntake, _ := runstate.DotPathString(vars, "intake.change_size"); gotIntake != "medium" {
			t.Fatalf("intake.change_size=%q want medium", gotIntake)
		}
		cards := feedbackCards(t, h, sessID, run.ID)
		if len(cards) != 1 || cards[0].WorkflowFeedback.Answer != "medium — same-name note" {
			t.Fatalf("same-name current cards=%+v", cards)
		}
	})

	t.Run("same-name other explicit choice phase does not misroute intake and both phases answer sequentially with independent cards", func(t *testing.T) {
		h, sessID, run := setup(t, def.Manifest{
			ID: "same-name-other-phase", Version: "1.0.0",
			PhaseDefs: []def.PhaseDef{
				{
					ID: "clarify", Intake: []string{"change_size"},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:change_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "change_size",
				},
				{
					ID: "change_size",
					OnEnter: def.PhaseOnEnter{
						RequestUserFeedback: &def.UserFeedbackPrompt{
							Prompt: "Other phase", ResponseType: wire.FeedbackResponseSingleChoice,
							Options: []string{"alpha", "beta"},
						},
					},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:change_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				},
				{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
			},
		})
		runs := h.Server.Admin.Workflow.RunControl.Workflows.Store.Runs

		// While in clarify, other phase's option must be rejected (no fallback to phase change_size).
		misrouteRec, _ := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"alpha"}, ExpectedRevision: run.Revision,
		})
		wantError(t, misrouteRec, wire.ApiErrorCodeDecisionChoiceInvalid)
		before, err := runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "reload before", err)
		if before.CurrentPhase != "clarify" || before.Revision != run.Revision {
			t.Fatalf("rejected option mutated run: %+v", before)
		}

		// Answer clarify's intake with valid intake option + comment; advances into explicit phase change_size.
		rec1, run2 := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"medium"}, Comment: "intake note", ExpectedRevision: run.Revision,
		})
		if rec1.Code != http.StatusOK || run2 == nil || run2.CurrentPhase != "change_size" {
			t.Fatalf("step1 status=%d run=%+v body=%s", rec1.Code, run2, rec1.Body.String())
		}

		// Now in explicit phase change_size, intake option "medium" must be rejected.
		wrongPhaseRec, _ := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"medium"}, ExpectedRevision: run2.Revision,
		})
		wantError(t, wrongPhaseRec, wire.ApiErrorCodeDecisionChoiceInvalid)

		// Answer explicit phase change_size with "alpha" + comment; advances to done.
		rec2, run3 := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"alpha"}, Comment: "phase note", ExpectedRevision: run2.Revision,
		})
		if rec2.Code != http.StatusOK || run3 == nil || run3.CurrentPhase != "done" {
			t.Fatalf("step2 status=%d run=%+v body=%s", rec2.Code, run3, rec2.Body.String())
		}

		// Reload vars and transcript cards: both phases have independent cards and answers.
		vars, err := runs.GetScaffoldVars(t.Context(), run.ID)
		testutil.FailErr(t, "vars after both", err)
		if gotIntake, _ := runstate.DotPathString(vars, "intake.change_size"); gotIntake != "medium" {
			t.Fatalf("intake.change_size=%q want medium", gotIntake)
		}
		cards := feedbackCards(t, h, sessID, run.ID)
		if len(cards) != 2 {
			t.Fatalf("want 2 independent cards on reload, got %d: %+v", len(cards), cards)
		}
		if cards[0].ID == cards[1].ID {
			t.Fatalf("cards collided on message ID %q", cards[0].ID)
		}
		if cards[0].WorkflowFeedback.Answer != "medium — intake note" {
			t.Fatalf("card[0] answer=%q want %q", cards[0].WorkflowFeedback.Answer, "medium — intake note")
		}
		if cards[1].WorkflowFeedback.Prompt != "Other phase" || cards[1].WorkflowFeedback.Answer != "alpha — phase note" {
			t.Fatalf("card[1]=%+v want Other phase / alpha — phase note", cards[1].WorkflowFeedback)
		}
	})

	t.Run("free-text feedback endpoint still resolves intake", func(t *testing.T) {
		h, sessID, run := setup(t, def.Manifest{
			ID: "intake-free-text", Version: "1.0.0",
			PhaseDefs: []def.PhaseDef{
				{
					ID: "clarify", Intake: []string{"change_size"},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:change_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				},
				{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
			},
		})
		rec, got := postFeedback(t, h, run.ID, "clarify", wire.ResolveUserFeedbackRequest{
			Response: "small", ExpectedRevision: run.Revision,
		})
		if rec.Code != http.StatusOK || got == nil || got.CurrentPhase != "done" {
			t.Fatalf("feedback status=%d run=%+v body=%s", rec.Code, got, rec.Body.String())
		}
		cards := feedbackCards(t, h, sessID, run.ID)
		if len(cards) != 1 || cards[0].WorkflowFeedback.Answer != "small" {
			t.Fatalf("free-text cards=%+v", cards)
		}
	})

	t.Run("two intake phases sharing a key reject stale phase-A revision after advancing to phase-B", func(t *testing.T) {
		h, sessID, run := setup(t, def.Manifest{
			ID: "two-intake-phases-same-key", Version: "1.0.0",
			PhaseDefs: []def.PhaseDef{
				{
					ID: "phase_a", Intake: []string{"change_size"},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision_received:change_size"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "phase_b",
				},
				{
					ID: "phase_b", Intake: []string{"change_size"},
					CompleteWhen: "gates_satisfied", Gates: []string{"user_decision:change_size,large"},
					AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto, Next: "done",
				},
				{ID: "done", Terminal: true, CompleteWhen: "orchestration_complete"},
			},
		})
		revA := run.Revision
		rec1, runB := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"small"}, Comment: "phase-a note", ExpectedRevision: revA,
		})
		if rec1.Code != http.StatusOK || runB == nil || runB.CurrentPhase != "phase_b" {
			t.Fatalf("phase_a status=%d run=%+v body=%s", rec1.Code, runB, rec1.Body.String())
		}
		// Replaying phase_a's revision while phase_b is pending must fail without mutating phase_b.
		staleRec, _ := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"large"}, ExpectedRevision: revA,
		})
		wantError(t, staleRec, wire.ApiErrorCodeWorkflowRevisionConflict)
		reloaded, err := h.Server.Admin.Workflow.RunControl.Workflows.Store.Runs.Get(t.Context(), run.ID)
		testutil.FailErr(t, "reload phase_b", err)
		if reloaded.CurrentPhase != "phase_b" || reloaded.Revision != runB.Revision {
			t.Fatalf("stale replay mutated phase_b: %+v", reloaded)
		}
		// Answering phase_b with its current revision succeeds and advances to done.
		rec2, runDone := postDecision(t, h, run.ID, "change_size", wire.ResolveWorkflowDecisionRequest{
			Choices: []string{"large"}, Comment: "phase-b note", ExpectedRevision: runB.Revision,
		})
		if rec2.Code != http.StatusOK || runDone == nil || runDone.CurrentPhase != "done" {
			t.Fatalf("phase_b status=%d run=%+v body=%s", rec2.Code, runDone, rec2.Body.String())
		}
		cards := feedbackCards(t, h, sessID, run.ID)
		if len(cards) != 2 || cards[1].WorkflowFeedback.Answer != "large — phase-b note" {
			t.Fatalf("phase_b cards=%+v", cards)
		}
	})
}
