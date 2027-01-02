package security

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestAdvanceBlockedUntilTopologyStageMarked(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "topo-gate",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:                "implement",
			CompleteWhen:      "topology_stage_complete",
			BindTopologyStage: "implement",
			Next:              "done",
		}, {ID: "done"}},
	})
	h, sess := buildWorkflowHarnessWithManifest(t, manifest)
	srv := h.Server
	workflowMgr := h.Workflows.Manager
	run := startHarnessRun(t, h, sess.ID, "topo-gate", "1.0.0")

	req := AuthedRequest(t, http.MethodPost, "/v1/workflow-runs/"+run.ID+"/advance", workflowCommandBody(t, srv, run.ID, nil))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("advance before stage complete status = %d body = %s", w.Code, w.Body.String())
	}

	wid := "w-" + run.ID + "-implement"
	_, err := h.DB.ExecContext(t.Context(), `INSERT OR IGNORE INTO workers (id, project_id, session_id, name, agent_type, scope_mode, workflow_run_id, operation_id, created_at, updated_at) SELECT ?, project_id, session_id, ?, 'implementer', 'read', id, ?, created_at, updated_at FROM workflow_runs WHERE id = ?`, wid, wid, "op-"+wid, run.ID)
	testutil.FailErr(t, "seed implement worker", err)
	if err := workflowMgr.Phases.RecordTopologyStages(t.Context(), run.ID, map[string]string{"implement": ""}, map[string][]string{"implement": {wid}}, ""); err != nil {
		testutil.FailErr(t, "workflowMgr.Phases.RecordTopologyStages failed", err)
	}
	req = AuthedRequest(t, http.MethodPost, "/v1/workflow-runs/"+run.ID+"/advance", workflowCommandBody(t, srv, run.ID, nil))
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("advance after stage complete status = %d body = %s", w.Code, w.Body.String())
	}
}

func TestUserDecisionAPIBlocksCasualChatAdvance(t *testing.T) {
	manifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID:      "decision-api",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{{
			ID:                 "confirm",
			CompleteWhen:       "user_decision:confirm,yes",
			AdvanceWhenGateMet: wire.AdvanceWhenGateMetAuto,
			OnEnter: workflowdef.PhaseOnEnter{
				RequestUserFeedback: &workflowdef.UserFeedbackPrompt{
					Prompt:       "Proceed?",
					ResponseType: wire.FeedbackResponseSingleChoice,
					Options:      []string{"yes", "no"},
				},
			},
		}},
	})
	h, sess := buildWorkflowHarnessWithManifest(t, manifest)
	srv := h.Server
	run := startHarnessRun(t, h, sess.ID, "decision-api", "1.0.0")

	acceptPromptHTTP(t, srv, sess.ID, "yes please")
	waitTranscriptContainsHTTP(t, srv, sess.ID, "yes please")
	// The chat's turn also writes to the run, so a command may name a revision
	// that has just moved. A client reads the run again and repeats it.
	command := func(path string, fields map[string]any) *httptest.ResponseRecorder {
		var w *httptest.ResponseRecorder
		testutil.WaitFor(t, path+" names the current revision", func() bool {
			req := AuthedRequest(t, http.MethodPost, "/v1/workflow-runs/"+run.ID+path, workflowCommandBody(t, srv, run.ID, fields))
			w = httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			return !strings.Contains(w.Body.String(), string(wire.ApiErrorCodeWorkflowRevisionConflict))
		})
		return w
	}

	if w := command("/advance", nil); w.Code != http.StatusConflict {
		t.Fatalf("advance after chat status = %d body = %s", w.Code, w.Body.String())
	}

	w := command("/decisions/confirm", map[string]any{"choice": "yes"})
	if w.Code != http.StatusOK {
		t.Fatalf("decision resolve status = %d body = %s", w.Code, w.Body.String())
	}
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if run.Status != wire.WorkflowRunStatusComplete {
		t.Fatalf("expected auto-advance to complete run after decision, status=%q phase=%q", run.Status, run.CurrentPhase)
	}
}
