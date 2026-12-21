package native

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/page"
)

func captureFixtureRoot(t *testing.T, name string) string {
	t.Helper()
	root := filepath.Join(testpath.ModuleRoot(), "test", "fixtures", "capture-page", name)
	abs, err := filepath.Abs(root)
	testutil.FailErr(t, "filepath.Abs failed", err)
	return abs
}

func TestMeasurePageToolRejectsMissingTarget(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	defer pages.Close(t.Context())
	if err := RegisterMeasurePageTool(reg, browser.NewPool(""), pages, nil); err != nil {
		testutil.FailErr(t, "RegisterMeasurePageTool failed", err)
	}
	_, err := reg.Run(context.Background(), page.MeasureToolName, map[string]any{
		"selectors": []any{"#box-a"},
	}, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	})
	if err == nil {
		t.Fatal("expected reject")
	}
	rej := &toolrejection.ToolReject{}
	ok := errors.As(err, &rej)
	if !ok || rej.Code != policycode.CaptureTargetInvalid {
		t.Fatalf("got %#v want CAPTURE_TARGET_INVALID", err)
	}
}

func TestMeasurePageToolRejectsEmptySelectors(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	defer pages.Close(t.Context())
	if err := RegisterMeasurePageTool(reg, browser.NewPool(""), pages, nil); err != nil {
		testutil.FailErr(t, "RegisterMeasurePageTool failed", err)
	}
	_, err := reg.Run(context.Background(), page.MeasureToolName, map[string]any{
		"project_dir": ".",
	}, tools.ToolContext{
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
		Source:  tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "main", Path: captureFixtureRoot(t, "geometry"), IsPrimary: true}}},
	})
	rej := &toolrejection.ToolReject{}
	ok := errors.As(err, &rej)
	if !ok || rej.Code != policycode.MeasureSelectorsRequired {
		t.Fatalf("got %#v want MEASURE_SELECTORS_REQUIRED", err)
	}
}

func TestMeasurePageToolRejectsLiveIDWithNavigationTarget(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	pages := pagesession.NewRegistry(pagesession.DefaultConfig())
	defer pages.Close(t.Context())
	testutil.FailErr(t, "RegisterMeasurePageTool", RegisterMeasurePageTool(reg, browser.NewPool(""), pages, nil))
	_, err := reg.Run(context.Background(), page.MeasureToolName, map[string]any{
		"id": "page-1", "url": "http://127.0.0.1:3000", "selectors": []any{"#target"},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s"},
		Effects:  tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	})
	rej := &toolrejection.ToolReject{}
	if !errors.As(err, &rej) || rej.Code != policycode.CaptureTargetInvalid {
		t.Fatalf("got %#v want CAPTURE_TARGET_INVALID", err)
	}
}
eResp); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if composeResp.Summary.Scope != wire.WorkflowScopeSession {
		t.Fatalf("scope = %q", composeResp.Summary.Scope)
	}
	if strings.TrimSpace(composeResp.EffectiveSummary.CoordinatorBrief) == "" {
		t.Fatal("expected coordinator_brief")
	}

	req = AuthedRequest(t, http.MethodGet, "/v1/workflows?session_id="+sess.ID, nil)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("catalog status = %d body = %s", w.Code, w.Body.String())
	}
	var listed wire.WorkflowListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	catalog := listed.Workflows
	found := false
	for _, item := range catalog {
		if item.ID == "hotfix-session" && item.Scope == wire.WorkflowScopeSession {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("catalog missing hotfix-session: %+v", catalog)
	}

	startBody := `{"workflow_id":"hotfix-session","workflow_version":"1.0.0"}`
	req = AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflow-runs", strings.NewReader(startBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("start run status = %d body = %s", w.Code, w.Body.String())
	}
	var run wire.WorkflowRun
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if run.WorkflowID != "hotfix-session" {
		t.Fatalf("workflow_id = %q", run.WorkflowID)
	}

	revised := string(manifestYAML)
	revised = strings.Replace(revised, "initial_posture: spec", "initial_posture: spec\n# revised", 1)
	req = AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflows/compose", strings.NewReader(revised))
	req.Header.Set("Content-Type", "application/yaml")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("second compose status = %d body = %s", w.Code, w.Body.String())
	}

	badAgent := `id: bad-agent-compose
version: 1.0.0
agents:
  - { id: totally-fake-agent-id, tools: profile }
phases:
  - id: only
    activity_label: Running
    complete_when: plan_stub_valid
`
	req = AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflows/compose", strings.NewReader(badAgent))
	req.Header.Set("Content-Type", "application/yaml")
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid agent status = %d body = %s", w.Code, w.Body.String())
	}
	var valErr workflowValidationFailure
	if err := json.Unmarshal(w.Body.Bytes(), &valErr); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if len(valErr.Details.Errors) == 0 || valErr.Details.Errors[0].Code != "unknown_agent" {
		t.Fatalf("errors = %+v", valErr.Details.Errors)
	}
}

func TestWorkflowComposeDryRunE2E(t *testing.T) {
	h := wiring.BuildForTest(t)
	srv := h.Server
	sess := createSessionHTTP(t, srv, t.TempDir())
	manifest := `id: dry-run-only
version: 1.0.0
extends: plan@1.0.0
phases:
  - id: research
    activity_label: Understanding the request
    next: build
  - id: build
    activity_label: Building the change
    invoke_workflow:
      workflow_id: implement
      version: "1.0.0"
      blueprint: none
    complete_when: gates_satisfied
    gates: [child_run_complete]
`
	req := AuthedRequest(t, http.MethodPost, "/v1/sessions/"+sess.ID+"/workflows/compose?dry_run=true", strings.NewReader(manifest))
	req.Header.Set("Content-Type", "application/yaml")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("dry_run compose status = %d body = %s", w.Code, w.Body.String())
	}

	req = AuthedRequest(t, http.MethodGet, "/v1/workflows?session_id="+sess.ID, nil)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("catalog status = %d body = %s", w.Code, w.Body.String())
	}
	var listed wire.WorkflowListResponse
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	catalog := listed.Workflows
	for _, item := range catalog {
		if item.ID == "dry-run-only" {
			t.Fatalf("dry_run stored workflow in catalog: %+v", catalog)
		}
	}
}
