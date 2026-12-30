package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestWorkflowManifestModeTransitionsE2E(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	store := h.Store
	blueprintMgr := h.Workflows.Blueprints
	sess := createSessionHTTP(t, srv, t.TempDir())
	ctx := t.Context()

	startBody := planStartBody
	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflow-runs", strings.NewReader(startBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d body = %s", w.Code, w.Body.String())
	}
	var run wire.WorkflowRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	planning, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "store.Get failed", err)
	if planning.Posture != wire.SessionPostureSpec {
		t.Fatalf("session posture after plan start = %q, want spec", planning.Posture)
	}
	run = advancePlanRunToExecuteHTTP(t, h, srv, blueprintMgr, sess, run)
	sessAfter, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "store.Get failed", err)
	if sessAfter.Posture != wire.SessionPostureBuild {
		t.Fatalf("session posture at execute = %q, want build", sessAfter.Posture)
	}
}

func TestWorkflowManifestGateBlockedE2E(t *testing.T) {
	gated := workflowdef.Manifest{
		ID:      "gated",
		Version: "1.0.0",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "verify", CompleteWhen: "gates_satisfied", Gates: []string{"evidence_passed:verify"}},
		},
	}
	gated.Phases = []string{"verify"}
	h := wiring.BuildForTest(t)
	h.RegisterManifest(gated)
	srv := h.Server
	projectDir := t.TempDir()
	sess := createSessionHTTP(t, srv, projectDir)

	run, err := h.Workflows.Manager.Starts.StartHuman(context.Background(), sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "gated", WorkflowVersion: "1.0.0",
	})
	testutil.FailErr(t, "h.Workflows.Manager.Starts.StartHuman failed", err)

	req := AuthedRequest(t, http.MethodPost, "/v1/workflow-runs/"+run.ID+"/advance", workflowCommandBody(t, srv, run.ID, nil))
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("advance status = %d body = %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "phase_gate_unmet") {
		t.Fatalf("body = %s", w.Body.String())
	}
}

func TestWorkflowCoordinatorProfileOverridesPostureE2E(t *testing.T) {
	readonly := workflowdef.Manifest{
		ID:                 "readonly-coord",
		Version:            "1.0.0",
		InitialPosture:     "spec",
		CoordinatorProfile: "worker_readonly",
		PhaseDefs: []workflowdef.PhaseDef{
			{ID: "work", CompleteWhen: "always"},
		},
	}
	readonly.Phases = []string{"work"}
	h := wiring.BuildForTest(t)
	h.RegisterManifest(readonly)
	srv := h.Server

	projectDir := t.TempDir()
	sess := createSessionWithPostureHTTP(t, srv, projectDir, wire.SessionPostureSpec)
	ctx := t.Context()

	got := promptToolProfile(t, h, sess.ID)
	if got != "coordinator" {
		t.Fatalf("before workflow profile = %q want coordinator", got)
	}

	if _, err := h.Workflows.Manager.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: "readonly-coord", WorkflowVersion: "1.0.0",
	}); err != nil {
		testutil.FailErr(t, "h.Workflows.Manager.Starts.StartHuman failed", err)
	}

	got = promptToolProfile(t, h, sess.ID)
	if got != "worker_readonly" {
		t.Fatalf("with manifest coordinator_profile profile = %q want worker_readonly", got)
	}
}

// promptToolProfile is the tool profile the chat's next prompt runs under.
func promptToolProfile(t *testing.T, h *wiring.Harness, sessionID string) string {
	t.Helper()
	sess, err := h.Store.Sessions.Get(t.Context(), sessionID)
	testutil.FailErr(t, "read the chat", err)
	profile, err := h.Sessions.Manager.Profiles.PromptToolProfile(t.Context(), sess)
	testutil.FailErr(t, "resolve the tool profile", err)
	return profile
}
