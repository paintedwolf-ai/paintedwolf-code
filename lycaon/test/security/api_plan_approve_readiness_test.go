package security

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestApprovePlanHTTPRejectsWhenNotReady(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop())
	srv := h.Server
	proj := CreateProjectHTTP(t, srv, t.TempDir())
	sess := CreateSessionForProjectHTTP(t, srv, proj.ID, wire.SessionPostureBuild)
	ctx := context.Background()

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
		testutil.FailErr(t, "unmarshal start run", err)
	}
	run = completePlanIntakeHTTP(t, h, run.ID)
	run = completePlanDepthAtNoneHTTP(t, h, run.ID, "research")
	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run before forcing approve", err)
	run = *current

	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.SetHostVar(vars, "phase_skipped.review", true)
	run.CurrentPhase = "approve"
	testutil.FailErr(t, "CommitState", runstatetest.SaveVars(ctx, h.Workflows.Manager.Store, &run, sess.WorkspacePath, vars))

	plan, err := h.Workflows.Blueprints.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get plan before reject", err)
	approveURL := "/v1/projects/" + url.PathEscape(proj.ID) + "/blueprints/" + url.PathEscape(plan.ID) + "/approve"
	req = AuthedRequest(t, http.MethodPost, approveURL, strings.NewReader(blueprintApprovalJSON(t, run, plan.Content)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("approve status = %d body = %s want 409", w.Code, w.Body.String())
	}
	var resp wire.ErrorResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		testutil.FailErr(t, "unmarshal approve error", err)
	}
	if resp.Code != "human_approval_not_ready" {
		t.Fatalf("code = %q want human_approval_not_ready (body = %s)", resp.Code, w.Body.String())
	}

	plan, err = h.Workflows.Blueprints.Get(ctx, run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "Get plan after reject", err)
	if plan.Status != wire.BlueprintStatusDraft {
		t.Fatalf("plan status = %q want draft", plan.Status)
	}
	active, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run after reject", err)
	if active.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", active.CurrentPhase)
	}
}

func TestApprovePlanHTTPPersistsBeforeAdvanceAndWakesCoordinator(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithRecordingLLM())
	limits := &approvalWakeLimits{}
	h.Sessions.Manager.Limits.SetProvider(limits)
	srv := h.Server
	proj := CreateProjectHTTP(t, srv, h.ProjectDir(t, "approval-wake"))
	sess := CreateSessionForProjectHTTP(t, srv, proj.ID, wire.SessionPostureBuild)
	ctx := context.Background()

	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflow-runs", strings.NewReader(planStartBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d body = %s", w.Code, w.Body.String())
	}
	var run wire.WorkflowRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		testutil.FailErr(t, "unmarshal start run", err)
	}
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)

	run = completePlanIntakeHTTP(t, h, run.ID)
	run = completePlanDepthAtNoneHTTP(t, h, run.ID, "research")
	SeedPlanStub(t, h.Workflows.Blueprints, run.ProjectID, run.BlueprintPath)
	run = advancePlanRunHTTP(t, srv, run.ID)
	if run.CurrentPhase == "review" {
		run = completePlanDepthAtNoneHTTP(t, h, run.ID, "review")
	}
	if run.CurrentPhase != "approve" {
		t.Fatalf("phase = %q want approve", run.CurrentPhase)
	}

	originalAdvanceHook := h.Workflows.Manager.Approvals.OnHumanApprovalAdvanced
	var sawApprovalAdvance atomic.Bool
	h.Workflows.Manager.Approvals.OnHumanApprovalAdvanced = func(ctx context.Context, advanced *wire.WorkflowRun) {
		if advanced.ID == run.ID && advanced.CurrentPhase == "execute" {
			plan, err := h.Workflows.Blueprints.Get(ctx, run.ProjectID, run.BlueprintPath)
			testutil.FailErr(t, "Get blueprint during workflow advance", err)
			if plan.Status != wire.BlueprintStatusApproved {
				t.Fatalf("blueprint status during workflow advance = %q want approved", plan.Status)
			}
			sawApprovalAdvance.Store(true)
		}
		if originalAdvanceHook != nil {
			originalAdvanceHook(ctx, advanced)
		}
	}
	requestCountBeforeApproval := len(h.Recording.AllRequests())
	if requestCountBeforeApproval != 0 {
		t.Fatalf("fixture preparation started %d model requests before approval", requestCountBeforeApproval)
	}
	releaseResponse := h.Recording.HoldResponses()
	defer releaseResponse()
	limits.enabled.Store(true)
	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "Get run before approve", err)
	plan, err := h.Workflows.Blueprints.Get(ctx, current.ProjectID, current.BlueprintPath)
	testutil.FailErr(t, "Get plan before approve", err)
	approveURL := "/v1/projects/" + url.PathEscape(proj.ID) + "/blueprints/" + url.PathEscape(plan.ID) + "/approve"
	req = AuthedRequest(t, http.MethodPost, approveURL, strings.NewReader(blueprintApprovalJSON(t, *current, plan.Content)))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("approve status = %d body = %s", w.Code, w.Body.String())
	}
	var approved wire.Blueprint
	testutil.FailErr(t, "read approved blueprint", json.Unmarshal(w.Body.Bytes(), &approved))
	actions := h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Actions
	outcome, err := actions.Await(t.Context(), approved.ContinuationID)
	testutil.FailErr(t, "await approval", err)
	if outcome.State != wire.ContinuationStateContinued || outcome.TurnID == "" || !sawApprovalAdvance.Load() {
		t.Fatalf("approval outcome = %+v", outcome)
	}
	reqSeen, err := h.Recording.AwaitRequest(t.Context(), requestCountBeforeApproval)
	testutil.FailErr(t, "await implementation request", err)
	if reqSeen.Debug.SessionID != sess.ID || !reqSeen.Debug.HostTurn || len(reqSeen.Messages) == 0 {
		t.Fatalf("implementation request session = %q", reqSeen.Debug.SessionID)
	}
	for _, turn := range h.Sessions.Manager.Coordinator.Runtime.CoordinatorLoop().Outcomes.For(sess.ID).Turns.Snapshot() {
		if turn.TurnID == outcome.TurnID && !turn.SettledAt.IsZero() {
			t.Fatalf("approval waited through settlement: %+v", turn)
		}
	}
	releaseResponse()
	h.Sessions.Manager.Coordinator.WaitForTurns(ctx)
	bundle := httptest.NewRecorder()
	srv.ServeHTTP(bundle, AuthedRequest(t, http.MethodGet, "/v1/diagnostics/export", nil))
	if bundle.Code != http.StatusOK {
		t.Fatalf("diagnostics export: %d %s", bundle.Code, bundle.Body.String())
	}
	archive, err := zip.NewReader(bytes.NewReader(bundle.Body.Bytes()), int64(bundle.Body.Len()))
	testutil.FailErr(t, "open diagnostics", err)
	entry, err := archive.Open("action-outcomes.json")
	testutil.FailErr(t, "open outcome trail", err)
	defer entry.Close()
	var trails map[string]actionoutcome.Trail
	testutil.FailErr(t, "decode outcome trail", json.NewDecoder(entry).Decode(&trails))
	trail := trails[sess.ID]
	var foundWake, foundTurn, foundAction bool
	for _, w := range trail.Wakes {
		if w.ContinuationID == approved.ContinuationID && w.TurnID == outcome.TurnID {
			foundWake = true
		}
	}
	for _, v := range trail.Turns {
		if v.TurnID == outcome.TurnID && !v.SettledAt.IsZero() {
			foundTurn = true
		}
	}
	for _, v := range trail.Continuations {
		if v.ContinuationID == approved.ContinuationID && v.TurnID == outcome.TurnID {
			foundAction = true
		}
	}
	if !foundWake || !foundTurn || !foundAction {
		t.Fatalf("approval trail: %+v", trail)
	}
	history, err := h.Workflows.Manager.Store.Runs.ListBySession(ctx, sess.ID, 100, nil)
	testutil.FailErr(t, "list workflows after approval", err)
	for _, child := range history {
		if child.ParentRunID != nil && *child.ParentRunID == run.ID && child.WorkflowID == "implement" {
			if child.Status != wire.WorkflowRunStatusRunning && child.Status != wire.WorkflowRunStatusComplete {
				t.Fatalf("approved implementation workflow status = %s", child.Status)
			}
			return
		}
	}
	t.Fatalf("approval did not start an implementation child: %+v", history)
}

// Fixture preparation drives phases directly. Only the approval under test may
// start the model, otherwise a mock turn races those writes and consumes wakes.
type approvalWakeLimits struct{ enabled atomic.Bool }

func (l *approvalWakeLimits) SessionLimits(string) settings.SessionLimits {
	limits := settings.DefaultSessionLimits()
	enabled := l.enabled.Load()
	limits.CoordinatorLoop = &enabled
	return limits
}

func blueprintApprovalJSON(t *testing.T, run wire.WorkflowRun, content string) string {
	t.Helper()
	raw, err := json.Marshal(wire.BlueprintApproveRequest{
		WorkflowRunID:    run.ID,
		ExpectedRevision: run.Revision,
		ContentDigest:    workflowdef.HashBlueprintContent(content),
	})
	testutil.FailErr(t, "marshal blueprint approval", err)
	return string(raw)
}
