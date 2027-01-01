package security

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"slices"

	"github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workflowrowstest"
	"github.com/lycaon/lycaon/internal/workflow"
	"github.com/lycaon/lycaon/internal/workflow/runrows"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestAdvanceRowAndHTTPParity(t *testing.T) {
	parity := newAdvanceParityRig(t)

	t.Run("happy path returns matching run state", func(t *testing.T) {
		httpRun := parity.startRunHTTP(t, "parity-coord", "1.0.0")
		toolRun := parity.startRunTool(t, "parity-coord", "1.0.0")
		parity.seedReady(t, httpRun.ID)
		parity.seedReady(t, toolRun.ID)

		httpStatus, httpRunOut, httpErr := parity.advanceHTTP(t, httpRun.ID)
		rowRunOut, rowErr := parity.advanceRow(t)

		if httpStatus != http.StatusOK || httpRunOut == nil {
			t.Fatalf("http advance status = %d body = %+v", httpStatus, httpErr)
		}
		if rowErr != nil || rowRunOut == nil {
			t.Fatalf("row advance: run %v, error %v", rowRunOut, rowErr)
		}
		if httpRunOut.CurrentPhase != rowRunOut.CurrentPhase {
			t.Fatalf("phase divergence: http=%q row=%q", httpRunOut.CurrentPhase, rowRunOut.CurrentPhase)
		}
		if httpRunOut.WorkflowID != rowRunOut.WorkflowID {
			t.Fatalf("workflow id divergence: http=%q row=%q", httpRunOut.WorkflowID, rowRunOut.WorkflowID)
		}
		if httpRunOut.Status != rowRunOut.Status {
			t.Fatalf("status divergence: http=%q row=%q", httpRunOut.Status, rowRunOut.Status)
		}
	})

	t.Run("phase_gate_unmet exposes matching error shape", func(t *testing.T) {
		// Each case starts with independent workflow state.
		parity := newAdvanceParityRig(t)
		httpRun := parity.startRunHTTP(t, "parity-coord", "1.0.0")
		_ = parity.startRunTool(t, "parity-coord", "1.0.0")

		// With ready unseeded, the var_truthy:ready gate stays unmet for both.
		httpStatus, _, httpErr := parity.advanceHTTP(t, httpRun.ID)
		_, rowErr := parity.advanceRow(t)

		if httpStatus != http.StatusConflict || httpErr.Code != "phase_gate_unmet" {
			t.Fatalf("http status = %d code = %q, want 409 phase_gate_unmet", httpStatus, httpErr.Code)
		}
		row := workflowrowstest.RequireRefusal(t, rowErr, policycode.WorkflowTransitionNotArmed).Data
		phase, _ := httpErr.Details["phase"].(string)
		if phase == "" || phase != row["phase"] {
			t.Fatalf("phase divergence: http=%q row=%q", phase, row["phase"])
		}
		httpLeaves := stringSliceDetail(httpErr.Details["failed_leaves"])
		rowLeaves, _ := row["failed_leaves"].([]string)
		if len(rowLeaves) == 0 || !slices.Equal(httpLeaves, rowLeaves) {
			t.Fatalf("failed_leaves divergence: http=%v row=%v", httpLeaves, rowLeaves)
		}
	})

	t.Run("no active run yields parallel rejections", func(t *testing.T) {
		parity := newAdvanceParityRig(t)
		exitReq := workflowExitRequest(t, parity.srv, parity.toolSession.ID, "test")
		exitW := httptest.NewRecorder()
		parity.srv.ServeHTTP(exitW, exitReq)
		if exitW.Code != http.StatusOK {
			t.Fatalf("exit ambient status = %d body = %s", exitW.Code, exitW.Body.String())
		}
		active, err := parity.wfMgr.Store.Runs.ActiveBySession(t.Context(), parity.toolSession.ID)
		if err != nil || active != nil {
			t.Fatalf("ambient exit left active workflow: %+v; error=%v", active, err)
		}
		// No catalog run is started.
		httpStatus, _, httpErr := parity.advanceUnknownRunHTTP(t, "nonexistent-run-id")
		_, rowErr := parity.advanceRow(t)

		if httpStatus < 400 || httpErr.Code == "" {
			t.Fatalf("http status = %d code = %q, want a refusal", httpStatus, httpErr.Code)
		}
		workflowrowstest.RequireRefusal(t, rowErr, policycode.WorkflowTransitionInactive)
	})

	t.Run("gate-unmet HTTP path queues KickGateBlocked nudge", func(t *testing.T) {
		// HTTP advance queues feedback; a row gets the gate details directly.
		parity := newAdvanceParityRig(t)
		httpRun := parity.startRunHTTP(t, "parity-coord", "1.0.0")
		// A startup turn already in flight ignores the held lane and would take the kick.
		parity.sessionMgr.Coordinator.WaitForTurns(t.Context())
		// Holding the execution lane keeps the coordinator loop from consuming the
		// kick before it is read.
		finishExecution := parity.sessionMgr.Runner.Coordinator.CoordinatorLoop().Admission.BeginPromptExecution(t.Context(), parity.httpSession.ID)
		defer finishExecution()
		// Drain startup feedback to isolate the failed-advance event.
		parity.sessionMgr.Runner.Coordinator.Kicks().ClearPending(parity.httpSession.ID)

		status, _, errBody := parity.advanceHTTP(t, httpRun.ID)
		if status != http.StatusConflict {
			t.Fatalf("status = %d want 409", status)
		}
		if errBody.Code != "phase_gate_unmet" {
			t.Fatalf("code = %q", errBody.Code)
		}
		kickID, ok := parity.sessionMgr.Runner.Coordinator.Kicks().PeekPendingKickID(parity.httpSession.ID)
		if !ok || kickID != anchor.InformRender(anchor.GateBlocked) {
			t.Fatalf("pending kick = %q, %v want %q", kickID, ok, anchor.InformRender(anchor.GateBlocked))
		}
	})
}

// --- helpers -----------------------------------------------------------------

type advanceParityRig struct {
	srv          *api.Server
	wfMgr        *workflow.RunManager
	blueprintMgr *blueprint.Manager
	sessionMgr   *session.Host
	database     db.Handle
	httpSession  wire.Session
	toolSession  wire.Session
}

// The fixture uses coordinator advance so both entry points are available.
const parityCoordWorkflowYAML = `id: parity-coord
version: 1.0.0
trigger: /parity-coord
request:
  question: What should the parity run exercise?
initial_posture: build
agents:
  - { id: repo-researcher, tools: profile }
phases:
  - id: gate
    activity_label: Waiting on the parity gate
    complete_when: var_truthy:ready
    next: done
  - id: done
    activity_label: Parity run complete
    terminal: true
    complete_when: orchestration_complete
rules:
  - config/packs/painted-wolf/platform/host/posture-rules/coordinator.yaml
`

// The overlay loader discovers workflows in named subdirectories.
func installParityCoordWorkflow(t *testing.T, projectDir string) {
	t.Helper()
	dir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "parity-coord")
	testutil.FailErr(t, "mkdir project workflows", os.MkdirAll(dir, 0o755))
	testutil.FailErr(t, "write parity workflow overlay",
		os.WriteFile(filepath.Join(dir, "workflow.yaml"), []byte(parityCoordWorkflowYAML), 0o644))
}

func newAdvanceParityRig(t *testing.T) *advanceParityRig {
	t.Helper()
	h := wiring.BuildForTest(t)
	httpDir := t.TempDir()
	toolDir := t.TempDir()
	installParityCoordWorkflow(t, httpDir)
	installParityCoordWorkflow(t, toolDir)
	httpProj := CreateProjectHTTP(t, h.Server, httpDir)
	httpSession := CreateSessionForProjectHTTP(t, h.Server, httpProj.ID, wire.SessionPostureBuild)
	toolProj := CreateProjectHTTP(t, h.Server, toolDir)
	toolSession := CreateSessionForProjectHTTP(t, h.Server, toolProj.ID, wire.SessionPostureBuild)
	return &advanceParityRig{
		srv:          h.Server,
		wfMgr:        h.Workflows.Manager,
		blueprintMgr: h.Workflows.Blueprints,
		sessionMgr:   h.Sessions.Manager,
		database:     h.DB,
		httpSession:  httpSession,
		toolSession:  toolSession,
	}
}

func (p *advanceParityRig) startRunHTTP(t *testing.T, workflowID, version string) wire.WorkflowRun {
	t.Helper()
	return p.startRun(t, p.httpSession.ID, workflowID, version)
}

func (p *advanceParityRig) startRunTool(t *testing.T, workflowID, version string) wire.WorkflowRun {
	t.Helper()
	return p.startRun(t, p.toolSession.ID, workflowID, version)
}

func (p *advanceParityRig) startRun(t *testing.T, sessionID, workflowID, version string) wire.WorkflowRun {
	t.Helper()
	body := `{"workflow_id":"` + workflowID + `","workflow_version":"` + version + `","request":"Exercise the parity gate"}`
	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sessionID+"/workflow-runs", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	p.srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("start status = %d body = %s", w.Code, w.Body.String())
	}
	var run wire.WorkflowRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	return run
}

func (p *advanceParityRig) advanceUnknownRunHTTP(t *testing.T, runID string) (int, *wire.WorkflowRun, wire.ErrorResponse) {
	t.Helper()
	return p.advanceHTTPBody(t, runID, unknownRunCommandBody(t, runID))
}

func (p *advanceParityRig) advanceHTTP(t *testing.T, runID string) (int, *wire.WorkflowRun, wire.ErrorResponse) {
	t.Helper()
	return p.advanceHTTPBody(t, runID, workflowCommandBody(t, p.srv, runID, nil))
}

func (p *advanceParityRig) advanceHTTPBody(t *testing.T, runID string, body *strings.Reader) (int, *wire.WorkflowRun, wire.ErrorResponse) {
	t.Helper()
	req := AuthedRequest(t, http.MethodPost, "/v1/workflow-runs/"+runID+"/advance", body)
	w := httptest.NewRecorder()
	p.srv.ServeHTTP(w, req)
	if w.Code == http.StatusOK {
		var run wire.WorkflowRun
		if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
			t.Fatalf("decode run: %v body = %s", err, w.Body.String())
		}
		return w.Code, &run, wire.ErrorResponse{}
	}
	return w.Code, nil, DecodeAPIError(t, w)
}

// advanceRow leaves the phase as the coordinator does, with a phase_exits row.
func (p *advanceParityRig) advanceRow(t *testing.T) (*wire.WorkflowRun, error) {
	t.Helper()
	active, err := p.wfMgr.Store.Runs.ActiveBySession(t.Context(), p.toolSession.ID)
	testutil.FailErr(t, "find the run", err)
	_, err = workflowrowstest.New(t, p.database, p.wfMgr).Insert(t.Context(), p.toolSession.ID, runrows.LeavePhase, map[string]any{})
	if err != nil {
		return nil, err
	}
	// The exit may have ended the run, so it is read by its ID.
	run, err := p.wfMgr.Store.Runs.Get(t.Context(), active.ID)
	testutil.FailErr(t, "read the run", err)
	return run, nil
}

// seedReady satisfies the parity-coord gate (var_truthy:ready) for a run.
func (p *advanceParityRig) seedReady(t *testing.T, runID string) {
	t.Helper()
	ctx := context.Background()
	run, err := p.wfMgr.Store.Runs.Get(ctx, runID)
	testutil.FailErr(t, "get run", err)
	vars, err := p.wfMgr.Store.Runs.GetScaffoldVars(ctx, runID)
	testutil.FailErr(t, "get scaffold vars", err)
	vars = runstate.SetHostVar(vars, "ready", true)
	testutil.FailErr(t, "upsert scaffold state",
		p.wfMgr.Store.State.UpdateVars(ctx, run, "", vars))
}

func stringSliceDetail(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s, _ := item.(string)
		out = append(out, s)
	}
	return out
}
