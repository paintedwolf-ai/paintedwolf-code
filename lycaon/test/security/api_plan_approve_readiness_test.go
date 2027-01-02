package security

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/runstate/runstatetest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// Approval is decided from the plan as it is when asked: a plan that lacks
// something, or that cannot be read, is refused, and the same run accepts it
// once it is corrected or readable again. Each change of the plan shows in the
// run view without another write to the run.
func TestApprovalFollowsThePlanAsItIsNow(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithoutCoordinatorLoop())
	proj := CreateProjectHTTP(t, h.Server, t.TempDir())
	sess := CreateSessionForProjectHTTP(t, h.Server, proj.ID, wire.SessionPostureBuild)
	ctx := t.Context()
	run := planAtApprovalHTTP(t, h, sess)

	requireRefused := func(why string) {
		t.Helper()
		code, body := approvePlanHTTP(t, h, run.ID)
		if code != http.StatusConflict {
			t.Fatalf("approve plan that %s: status = %d, want %d; body = %s", why, code, http.StatusConflict, body)
		}
		var errResp wire.ErrorResponse
		testutil.FailErr(t, "decode refused approval response", json.Unmarshal([]byte(body), &errResp))
		if errResp.Code != wire.ApiErrorCodeHumanApprovalNotReady {
			t.Fatalf("approve plan that %s: code = %q, want %q; body = %s", why, errResp.Code, wire.ApiErrorCodeHumanApprovalNotReady, body)
		}
		current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
		testutil.FailErr(t, "read run", err)
		plan, err := h.Workflows.Blueprints.Get(ctx, proj.ID, current.BlueprintPath)
		testutil.FailErr(t, "read plan", err)
		if current.CurrentPhase != "approve" || plan.Status != wire.BlueprintStatusDraft {
			t.Fatalf("refused approval left phase %q, plan %q", current.CurrentPhase, plan.Status)
		}
	}
	requireRefused("was never written")

	lackingGoal := strings.Replace(conditionstest.PlanWithTasks, "## Goal", "## Notes", 1)
	view := writePlanHTTP(t, h, run.ID, lackingGoal)
	if view.HumanApprovalAwaiting || !slices.Equal(view.BlueprintMissing, []string{"Goal"}) {
		t.Fatalf("run view of a plan lacking Goal = %+v, want missing [Goal]", view)
	}
	requireRefused("lacks Goal")

	lackingAssumptions := strings.Replace(conditionstest.PlanWithTasks, "## Assumptions", "## Context", 1)
	view = writePlanHTTP(t, h, run.ID, lackingAssumptions)
	if view.HumanApprovalAwaiting || !slices.Equal(view.BlueprintMissing, []string{"Assumptions"}) {
		t.Fatalf("run view of a plan lacking Assumptions = %+v, want missing [Assumptions]", view)
	}
	requireRefused("lacks Assumptions")

	view = writePlanHTTP(t, h, run.ID, conditionstest.PlanWithTasks)
	if !view.HumanApprovalAwaiting || len(view.BlueprintMissing) != 0 {
		t.Fatalf("run view of a corrected plan = %+v", view)
	}

	current, err := h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "read run", err)
	plan, err := h.Workflows.Blueprints.Get(ctx, proj.ID, current.BlueprintPath)
	testutil.FailErr(t, "read plan", err)
	folder := filepath.Dir(filepath.Join(sess.WorkspacePath, current.BlueprintPath))
	testutil.FailErr(t, "move plan folder away", os.Rename(folder, folder+".away"))
	testutil.FailErr(t, "block plan folder", os.WriteFile(folder, nil, 0o600))
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "read run variables", err)
	if approval, err := h.Workflows.Manager.Approvals.CurrentApproval(ctx, current, vars); err == nil || approval.Awaiting() {
		t.Fatalf("approval of an unreadable plan = %+v, %v", approval, err)
	}
	if code, body := postApprovalHTTP(t, h, proj.ID, plan.ID, wire.BlueprintApproveRequest{
		WorkflowRunID: run.ID, ExpectedRevision: current.Revision, ContentDigest: workflowdef.HashBlueprintContent(plan.Content),
	}); code == http.StatusOK {
		t.Fatalf("approved an unreadable plan: %s", body)
	}
	testutil.FailErr(t, "unblock plan folder", os.Remove(folder))
	testutil.FailErr(t, "restore plan folder", os.Rename(folder+".away", folder))

	if code, body := approvePlanHTTP(t, h, run.ID); code != http.StatusOK {
		t.Fatalf("approve a corrected, readable plan = %d %s", code, body)
	}
	current, err = h.Workflows.Manager.Store.Runs.Get(ctx, run.ID)
	testutil.FailErr(t, "read approved run", err)
	if current.CurrentPhase == "approve" {
		t.Fatal("the approved run stayed in its approval phase")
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

	originalPhaseEnter := h.Workflows.Manager.Phases.PhaseEnterHook
	var sawApprovalAdvance atomic.Bool
	h.Workflows.Manager.Phases.PhaseEnterHook = func(ctx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc != nil && rc.RunID == run.ID && rc.Phase == "execute" {
			plan, err := h.Workflows.Blueprints.Get(ctx, run.ProjectID, run.BlueprintPath)
			testutil.FailErr(t, "Get blueprint during workflow advance", err)
			if plan.Status != wire.BlueprintStatusApproved {
				t.Fatalf("blueprint status during workflow advance = %q want approved", plan.Status)
			}
			sawApprovalAdvance.Store(true)
		}
		if originalPhaseEnter != nil {
			return originalPhaseEnter(ctx, rc, def)
		}
		return nil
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

// planAtApprovalHTTP starts a plan and moves it to its approval phase before
// the plan is written.
func planAtApprovalHTTP(t *testing.T, h *wiring.Harness, sess wire.Session) wire.WorkflowRun {
	t.Helper()
	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflow-runs", strings.NewReader(planStartBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d body = %s", w.Code, w.Body.String())
	}
	var run wire.WorkflowRun
	testutil.FailErr(t, "read started run", json.Unmarshal(w.Body.Bytes(), &run))
	run = completePlanIntakeHTTP(t, h, run.ID)
	run = completePlanDepthAtNoneHTTP(t, h, run.ID, "research")
	current, err := h.Workflows.Manager.Store.Runs.Get(t.Context(), run.ID)
	testutil.FailErr(t, "read run", err)
	vars, err := h.Workflows.Manager.Store.Runs.GetScaffoldVars(t.Context(), run.ID)
	testutil.FailErr(t, "read run variables", err)
	manifest, err := h.Workflows.Manager.Resolver.ForRun(t.Context(), current)
	testutil.FailErr(t, "resolve workflow", err)
	phase, _ := manifest.PhaseByID("approve")
	vars = runstate.SetHostVar(vars, "phase_skipped.review", true)
	vars = runstate.StampHumanApprovalPhase(vars, phase.HumanApproval, current.BlueprintPath)
	current.CurrentPhase = phase.ID
	testutil.FailErr(t, "enter the approval phase", runstatetest.SaveVars(t.Context(), h.Workflows.Manager.Store, current, sess.WorkspacePath, vars))
	return *current
}

// writePlanHTTP saves the plan as Den does and returns the run view that the
// save publishes.
func writePlanHTTP(t *testing.T, h *wiring.Harness, runID, content string) wire.WorkflowRunUi {
	t.Helper()
	run, err := h.Workflows.Manager.Store.Runs.Get(t.Context(), runID)
	testutil.FailErr(t, "read run", err)
	plan, err := h.Workflows.Blueprints.Get(t.Context(), run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "read plan", err)
	stream, unsubscribe, err := h.Events.Subscribe(t.Context(), events.Subscription{Project: run.ProjectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe to run updates", err)
	defer unsubscribe()
	body, err := json.Marshal(wire.UpdateBlueprintRequest{Content: &content})
	testutil.FailErr(t, "encode plan", err)
	req := AuthedRequest(t, http.MethodPatch, "/v1/projects/"+url.PathEscape(run.ProjectID)+"/blueprints/"+url.PathEscape(plan.ID), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("save plan = %d %s", w.Code, w.Body.String())
	}
	saved, err := h.Workflows.Blueprints.Get(t.Context(), run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "read saved plan", err)
	for {
		select {
		case event := <-stream:
			raw, err := json.Marshal(event.Data)
			testutil.FailErr(t, "encode run event", err)
			var update wire.WorkflowEvent
			if json.Unmarshal(raw, &update) != nil || update.WorkflowRunID != runID || update.Run == nil || update.Run.UI == nil {
				continue
			}
			if at := update.Run.UI.PlanRevisionAt; at != nil && !at.Before(saved.UpdatedAt) {
				return *update.Run.UI
			}
		case <-t.Context().Done():
			t.Fatal("saving the plan published no run view")
		}
	}
}

func approvePlanHTTP(t *testing.T, h *wiring.Harness, runID string) (int, string) {
	t.Helper()
	run, err := h.Workflows.Manager.Store.Runs.Get(t.Context(), runID)
	testutil.FailErr(t, "read run", err)
	plan, err := h.Workflows.Blueprints.Get(t.Context(), run.ProjectID, run.BlueprintPath)
	testutil.FailErr(t, "read plan", err)
	return postApprovalHTTP(t, h, run.ProjectID, plan.ID, wire.BlueprintApproveRequest{
		WorkflowRunID: run.ID, ExpectedRevision: run.Revision, ContentDigest: workflowdef.HashBlueprintContent(plan.Content),
	})
}

func postApprovalHTTP(t *testing.T, h *wiring.Harness, projectID, planID string, approval wire.BlueprintApproveRequest) (int, string) {
	t.Helper()
	body, err := json.Marshal(approval)
	testutil.FailErr(t, "encode approval", err)
	req := AuthedRequest(t, http.MethodPost, "/v1/projects/"+url.PathEscape(projectID)+"/blueprints/"+url.PathEscape(planID)+"/approve", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.Server.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}
