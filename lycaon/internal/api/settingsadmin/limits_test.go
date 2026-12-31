package settingsadmin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/apitestdeps"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestValidateLimitsPatch(t *testing.T) {
	cases := []struct {
		name      string
		raw       map[string]any
		in        wire.SettingsLimitsPatch
		wantField string
		wantMsg   string
	}{
		{
			name: "valid",
			raw: map[string]any{
				"max_iterations":                   5,
				"overlay_promote_max_iterations":   30,
				"max_tool_result_bytes":            1024,
				"max_coordinator_loop_cycles":      4,
				"llm_turn_timeout_ms":              3600000,
				"coordinator_host_turn_timeout_ms": 3600000,
				"coordinator_max_sleep_ms":         3600000,
				"await_parent_workers_timeout_ms":  3600000,
			},
			in: wire.SettingsLimitsPatch{
				MaxIterations:                new(5),
				OverlayPromoteMaxIterations:  new(30),
				MaxToolResultBytes:           new(1024),
				MaxCoordinatorLoopCycles:     new(4),
				LLMTurnTimeoutMs:             new(3600000),
				CoordinatorHostTurnTimeoutMs: new(3600000),
				CoordinatorMaxSleepMs:        new(3600000),
				AwaitParentWorkersTimeoutMs:  new(3600000),
			},
		},
		{
			name:      "max_iterations zero",
			raw:       map[string]any{"max_iterations": 0},
			in:        wire.SettingsLimitsPatch{MaxIterations: new(0)},
			wantField: "max_iterations",
			wantMsg:   "max_iterations must be >= 1",
		},
		{
			name:      "max_iterations negative",
			raw:       map[string]any{"max_iterations": -1},
			in:        wire.SettingsLimitsPatch{MaxIterations: new(-1)},
			wantField: "max_iterations",
			wantMsg:   "max_iterations must be >= 1",
		},
		{
			name:      "max_tool_result_bytes negative",
			raw:       map[string]any{"max_tool_result_bytes": -1},
			in:        wire.SettingsLimitsPatch{MaxToolResultBytes: new(-1)},
			wantField: "max_tool_result_bytes",
			wantMsg:   "max_tool_result_bytes must be >= 0",
		},
		{
			name:      "max_coordinator_loop_cycles negative",
			raw:       map[string]any{"max_coordinator_loop_cycles": -1},
			in:        wire.SettingsLimitsPatch{MaxCoordinatorLoopCycles: new(-1)},
			wantField: "max_coordinator_loop_cycles",
			wantMsg:   "max_coordinator_loop_cycles must be >= 0",
		},
		{
			name:      "sub-second timeout",
			raw:       map[string]any{"llm_turn_timeout_ms": 1500},
			in:        wire.SettingsLimitsPatch{LLMTurnTimeoutMs: new(1500)},
			wantField: "llm_turn_timeout_ms",
			wantMsg:   "llm_turn_timeout_ms must be a positive whole number of seconds in milliseconds",
		},
		{
			name:      "zero timeout",
			raw:       map[string]any{"coordinator_max_sleep_ms": 0},
			in:        wire.SettingsLimitsPatch{CoordinatorMaxSleepMs: new(0)},
			wantField: "coordinator_max_sleep_ms",
			wantMsg:   "coordinator_max_sleep_ms must be a positive whole number of seconds in milliseconds",
		},
		{
			name:      "warning ratio below range",
			raw:       map[string]any{"spend_warning_ratio": 0.09},
			in:        wire.SettingsLimitsPatch{SpendWarningRatio: new(0.09)},
			wantField: "spend_warning_ratio",
			wantMsg:   "spend_warning_ratio must be between 0.1 and 0.95",
		},
		{
			name:      "warning ratio above range",
			raw:       map[string]any{"spend_warning_ratio": 0.96},
			in:        wire.SettingsLimitsPatch{SpendWarningRatio: new(0.96)},
			wantField: "spend_warning_ratio",
			wantMsg:   "spend_warning_ratio must be between 0.1 and 0.95",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotField, gotMsg := validateLimitsPatch(tc.raw, tc.in)
			if gotField != tc.wantField || gotMsg != tc.wantMsg {
				t.Errorf("validateLimitsPatch(%+v, %+v) = (%q, %q), want (%q, %q)", tc.raw, tc.in, gotField, gotMsg, tc.wantField, tc.wantMsg)
			}
		})
	}
}

func TestLimitsPatchPreservesOmissionsAndResetsToInheritedValues(t *testing.T) {
	current := settings.SessionLimits{MaxIterations: 9, MaxCoordinatorLoopCycles: 6, MaxToolResultBytes: 12}
	inherited := settings.SessionLimits{MaxIterations: 17, MaxCoordinatorLoopCycles: 3, MaxToolResultBytes: 24}
	body := []byte(`{"max_iterations":null,"max_coordinator_loop_cycles":0}`)
	var raw map[string]any
	var patch wire.SettingsLimitsPatch
	testutil.FailErr(t, "decode patch presence", json.Unmarshal(body, &raw))
	testutil.FailErr(t, "decode patch values", json.Unmarshal(body, &patch))
	field, message := validateLimitsPatch(raw, patch)
	if field != "" || message != "" {
		t.Fatalf("valid reset and zero patch rejected: %s %s", field, message)
	}
	got := applyLimitsPatch(current, inherited, raw, patch)
	if got.MaxIterations != inherited.MaxIterations || got.MaxCoordinatorLoopCycles != 0 || got.MaxToolResultBytes != current.MaxToolResultBytes {
		t.Fatalf("merged limits = %+v", got)
	}
}

func TestHandleUpdateApprovalsUpdatesGlobalAndProjectPosture(t *testing.T) {
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	proj, err := deps.Projects.Create(t.Context(), project.CreateParams{
		Name:  "p",
		Roots: []project.AttachRootParams{{Path: t.TempDir()}},
	})
	testutil.FailErr(t, "create project for approval settings update", err)
	h := &Handler{
		Deps: Deps{
			Events:   deps.Events,
			Projects: deps.Projects,
			Sessions: deps.Sessions,
			Service:  deps.Settings,
		},
		responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
	}
	for _, target := range []string{
		"/v1/settings/approvals",
		"/v1/settings/approvals?scope=project&project_id=" + proj.ID,
	} {
		req := httptest.NewRequest(http.MethodPatch, target, strings.NewReader(`{"approval_posture":"strict"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.HandleUpdateApprovals(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("target=%s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	// Changing the global posture later must not overwrite the explicit equal project override.
	reqGlobal := httptest.NewRequest(http.MethodPatch, "/v1/settings/approvals", strings.NewReader(`{"approval_posture":"balanced"}`))
	reqGlobal.Header.Set("Content-Type", "application/json")
	recGlobal := httptest.NewRecorder()
	h.HandleUpdateApprovals(recGlobal, reqGlobal)
	if recGlobal.Code != http.StatusOK {
		t.Fatalf("global balanced patch status=%d body=%s", recGlobal.Code, recGlobal.Body.String())
	}

	reqGet := httptest.NewRequest(http.MethodGet, "/v1/settings/approvals?scope=project&project_id="+proj.ID, nil)
	recGet := httptest.NewRecorder()
	h.HandleGetApprovals(recGet, reqGet)
	if recGet.Code != http.StatusOK {
		t.Fatalf("project get status=%d body=%s", recGet.Code, recGet.Body.String())
	}
	var projResp wire.ApprovalConfigResponse
	testutil.FailErr(t, "decode project approvals", json.Unmarshal(recGet.Body.Bytes(), &projResp))
	if projResp.ApprovalPosture != "strict" {
		t.Fatalf("project approval_posture = %q after global change to balanced, want explicit strict", projResp.ApprovalPosture)
	}
	if projResp.FieldSources == nil || projResp.FieldSources.ApprovalPosture != "override" {
		t.Fatalf("project approval_posture field source = %+v, want override", projResp.FieldSources)
	}
	if projResp.Defaults == nil || projResp.Defaults.ApprovalPosture != "balanced" {
		t.Fatalf("project defaults = %+v, want global balanced", projResp.Defaults)
	}
}

type contextWindows map[llm.ModelRef]int

func (w contextWindows) ContextLength(provider, model string) int {
	return w[llm.ModelRef{ProviderID: provider, Model: model}]
}

// limitsFixture wires the settings handler to the session limits a dispatch
// resolves, with a project whose model policy differs from the global one.
type limitsFixture struct {
	deps    apitestdeps.Deps
	handler *Handler
	project *project.Project
}

func newLimitsFixture(t *testing.T) limitsFixture {
	t.Helper()
	deps := apitestdeps.Deps{}
	apitestdeps.Fill(t, &deps)
	proj, err := deps.Projects.Create(t.Context(), project.CreateParams{
		Name:  "p",
		Roots: []project.AttachRootParams{{Path: t.TempDir()}},
	})
	testutil.FailErr(t, "create project for limits", err)
	globalModel := llm.ModelRef{ProviderID: "global-provider", Model: "global-model"}
	projectModel := llm.ModelRef{ProviderID: "project-provider", Model: "project-model"}
	policies, err := llm.NewPolicyStoreAt(filepath.Join(t.TempDir(), "model-policy.yaml"))
	testutil.FailErr(t, "model policy store", err)
	testutil.FailErr(t, "global model policy", policies.PutGlobal(llm.ModelPolicy{Coordinator: globalModel}))
	testutil.FailErr(t, "project model policy", policies.PutProject(proj.Roots[0].Path, llm.ModelPolicy{Coordinator: projectModel}))
	trust, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
	testutil.FailErr(t, "trust surfaces", err)
	deps.Sessions.Workspace.SetTrust(trust)
	deps.Sessions.Limits.SetProvider(settings.ProjectLimitsAdapter{Store: deps.Settings.Limits})
	deps.Sessions.Limits.SetModelSources(policies, contextWindows{globalModel: 64000, projectModel: 32000})
	return limitsFixture{
		deps:    deps,
		project: proj,
		handler: &Handler{
			Deps: Deps{
				Events:   deps.Events,
				Projects: deps.Projects,
				Sessions: deps.Sessions,
				Service:  deps.Settings,
			},
			responses: &httpio.Responder{Logger: slog.New(slog.DiscardHandler)},
		},
	}
}

func (f limitsFixture) serve(method, target, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	if method == http.MethodGet {
		f.handler.HandleGetLimits(rec, req)
	} else {
		f.handler.HandleUpdateLimits(rec, req)
	}
	return rec
}

func (f limitsFixture) do(t *testing.T, method, target, body string) wire.SettingsLimitsResponse {
	t.Helper()
	rec := f.serve(method, target, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s %s status=%d body=%s", method, target, rec.Code, rec.Body.String())
	}
	var dto wire.SettingsLimitsResponse
	testutil.FailErr(t, "decode limits response", json.Unmarshal(rec.Body.Bytes(), &dto))
	return dto
}

func requireDispatchLimits(t *testing.T, label string, got wire.SettingsLimitsResponse, dispatch settings.SessionLimits) {
	t.Helper()
	if got.MaxToolResultBytes != dispatch.MaxToolResultBytes || got.MaxCoordinatorLoopCycles != dispatch.MaxCoordinatorLoopCycles || got.MaxIterations != dispatch.MaxIterations {
		t.Fatalf("%s response = tool bytes %d, loop cycles %d, iterations %d; dispatch resolves %d, %d, %d", label,
			got.MaxToolResultBytes, got.MaxCoordinatorLoopCycles, got.MaxIterations,
			dispatch.MaxToolResultBytes, dispatch.MaxCoordinatorLoopCycles, dispatch.MaxIterations)
	}
}

func TestLimitsResponsesMatchDispatchAndKeepStoredPreference(t *testing.T) {
	f := newLimitsFixture(t)
	globalTarget := "/v1/settings/limits"
	projectTarget := "/v1/settings/limits?scope=project&project_id=" + f.project.ID
	globalSession := &wire.Session{ID: "global-session"}
	projectSession := &wire.Session{ID: "project-session", ProjectID: f.project.ID}
	dispatch := func(sess *wire.Session) settings.SessionLimits {
		resolvedLimits, lookupErr := f.deps.Sessions.Limits.Effective(t.Context(), sess)
		if lookupErr != nil {
			t.Fatal(lookupErr)
		}
		return resolvedLimits
	}

	globalCeiling, projectCeiling := dispatch(globalSession), dispatch(projectSession)
	if projectCeiling.MaxToolResultBytes >= globalCeiling.MaxToolResultBytes || projectCeiling.MaxCoordinatorLoopCycles == globalCeiling.MaxCoordinatorLoopCycles {
		t.Fatalf("project model policy must lower the derived ceilings: global=%+v project=%+v", globalCeiling, projectCeiling)
	}
	requireDispatchLimits(t, "global GET with unset preferences", f.do(t, http.MethodGet, globalTarget, ""), globalCeiling)
	requireDispatchLimits(t, "project GET with unset preferences", f.do(t, http.MethodGet, projectTarget, ""), projectCeiling)

	above := globalCeiling.MaxToolResultBytes + 1
	capped := f.do(t, http.MethodPatch, globalTarget, fmt.Sprintf(`{"max_tool_result_bytes":%d}`, above))
	if capped.MaxToolResultBytes != globalCeiling.MaxToolResultBytes {
		t.Fatalf("override above the ceiling exposed %d, want ceiling %d", capped.MaxToolResultBytes, globalCeiling.MaxToolResultBytes)
	}
	if stored := f.deps.Settings.Limits.Get(llm.SettingsScopeGlobal, ""); stored.MaxToolResultBytes != above {
		t.Fatalf("stored max_tool_result_bytes = %d want %d", stored.MaxToolResultBytes, above)
	}
	requireDispatchLimits(t, "global PATCH above ceiling", capped, dispatch(globalSession))
	requireDispatchLimits(t, "global GET after PATCH", f.do(t, http.MethodGet, globalTarget, ""), dispatch(globalSession))

	// A device preference between the two ceilings stays effective globally and
	// is capped for the project, whose model policy derives the lower ceiling.
	between := projectCeiling.MaxToolResultBytes + 1
	kept := f.do(t, http.MethodPatch, globalTarget, fmt.Sprintf(`{"max_tool_result_bytes":%d}`, between))
	if kept.MaxToolResultBytes != between {
		t.Fatalf("override below the global ceiling exposed %d, want %d", kept.MaxToolResultBytes, between)
	}
	requireDispatchLimits(t, "global PATCH below ceiling", kept, dispatch(globalSession))
	projectLimits := f.do(t, http.MethodGet, projectTarget, "")
	if projectLimits.MaxToolResultBytes != projectCeiling.MaxToolResultBytes {
		t.Fatalf("project exposed %d, want its ceiling %d", projectLimits.MaxToolResultBytes, projectCeiling.MaxToolResultBytes)
	}
	requireDispatchLimits(t, "project GET", projectLimits, dispatch(projectSession))
	requireDispatchLimits(t, "project PATCH", f.do(t, http.MethodPatch, projectTarget, `{}`), dispatch(projectSession))
}

func TestProjectLimitsPatchRefusesDeviceOnlyFieldsWithoutSaving(t *testing.T) {
	f := newLimitsFixture(t)
	target := "/v1/settings/limits?scope=project&project_id=" + f.project.ID
	projectDir := f.project.Roots[0].Path
	spend := map[string]any{
		"session_spend_ceiling_nano_usd": 2_000_000_000,
		"spend_ceiling_enabled":          true,
		"spend_warning_ratio":            0.5,
		"spend_soft_stop":                false,
	}
	patchFields := reflect.TypeFor[wire.SettingsLimitsPatch]()
	for i := range patchFields.NumField() {
		field, _, _ := strings.Cut(patchFields.Field(i).Tag.Get("json"), ",")
		if _, ok := spend[field]; ok {
			continue
		}
		t.Run(field, func(t *testing.T) {
			before := f.deps.Settings.Limits.Get(llm.SettingsScopeProject, projectDir)
			body, err := json.Marshal(map[string]any{field: nil, "spend_ceiling_enabled": true, "session_spend_ceiling_nano_usd": 1_000_000_000})
			testutil.FailErr(t, "encode patch", err)
			rec := f.serve(http.MethodPatch, target, string(body))
			var refusal wire.ErrorResponse
			testutil.FailErr(t, "decode refusal", json.Unmarshal(rec.Body.Bytes(), &refusal))
			if rec.Code != http.StatusBadRequest || refusal.Code != wire.ApiErrorCodeProjectLimitsDeviceOnly {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if fields, _ := refusal.Details["fields"].([]any); len(fields) != 1 || fields[0] != field {
				t.Fatalf("refusal fields = %v, want [%s]", refusal.Details["fields"], field)
			}
			if after := f.deps.Settings.Limits.Get(llm.SettingsScopeProject, projectDir); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused patch changed project limits: before=%+v after=%+v", before, after)
			}
		})
	}

	body, err := json.Marshal(spend)
	testutil.FailErr(t, "encode spend patch", err)
	saved := f.do(t, http.MethodPatch, target, string(body))
	if saved.SessionSpendCeilingNanoUSD != 2_000_000_000 || !saved.SpendCeilingEnabled || saved.SpendWarningRatio != 0.5 || saved.SpendSoftStop {
		t.Fatalf("project spend patch did not apply: %+v", saved)
	}
}

func TestProjectSpendPatchesTheProjectCannotHoldAreRefused(t *testing.T) {
	f := newLimitsFixture(t)
	target := "/v1/settings/limits?scope=project&project_id=" + f.project.ID
	projectDir := f.project.Roots[0].Path
	refuse := func(t *testing.T, body string, code wire.ApiErrorCode, field string) {
		t.Helper()
		before := f.deps.Settings.Limits.Get(llm.SettingsScopeProject, projectDir)
		rec := f.serve(http.MethodPatch, target, body)
		var refusal wire.ErrorResponse
		testutil.FailErr(t, "decode refusal", json.Unmarshal(rec.Body.Bytes(), &refusal))
		if rec.Code != http.StatusBadRequest || refusal.Code != code || refusal.Details["field"] != field {
			t.Fatalf("%s: status=%d body=%s, want %s on %s", body, rec.Code, rec.Body.String(), code, field)
		}
		if after := f.deps.Settings.Limits.Get(llm.SettingsScopeProject, projectDir); !reflect.DeepEqual(after, before) {
			t.Fatalf("%s: refused patch changed project limits: before=%+v after=%+v", body, before, after)
		}
	}

	refuse(t, `{"spend_warning_ratio":0.5}`, wire.ApiErrorCodeProjectSpendCeilingRequired, "spend_warning_ratio")
	refuse(t, `{"spend_soft_stop":false}`, wire.ApiErrorCodeProjectSpendCeilingRequired, "spend_soft_stop")

	f.do(t, http.MethodPatch, "/v1/settings/limits", `{"spend_ceiling_enabled":true,"session_spend_ceiling_nano_usd":5000000000}`)
	refuse(t, `{"session_spend_ceiling_nano_usd":9000000000}`, wire.ApiErrorCodeProjectSpendLooser, "session_spend_ceiling_nano_usd")
	refuse(t, `{"spend_ceiling_enabled":false}`, wire.ApiErrorCodeProjectSpendLooser, "spend_ceiling_enabled")

	if got := f.do(t, http.MethodPatch, target, `{"spend_warning_ratio":0.5}`); got.SpendWarningRatio != 0.5 || got.SessionSpendCeilingNanoUSD != 5_000_000_000 {
		t.Fatalf("warning under the device ceiling = %+v", got)
	}
	if got := f.do(t, http.MethodPatch, target, `{"session_spend_ceiling_nano_usd":3000000000}`); got.SessionSpendCeilingNanoUSD != 3_000_000_000 || !got.SpendCeilingEnabled {
		t.Fatalf("tighter project ceiling = %+v", got)
	}
}
