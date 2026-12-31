package security

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestSettingsRoundTripE2E(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	base := httpSrv.URL

	initial := OpenAPIGetJSON[wire.ProviderListResponse](t, base, "/v1/providers", nil, http.StatusOK).Providers
	if len(initial) != 1 || initial[0].ID != llm.IncludedProviderID || initial[0].Configured {
		t.Fatalf("fresh config dir must expose only the unconfigured included provider, got %+v", initial)
	}
	kinds := settingsGetJSON[wire.ProviderKindListResponse](t, base, "/v1/provider-kinds").Kinds
	if len(kinds) == 0 {
		t.Fatal("expected ship provider kinds for the Add AI provider picker")
	}
	foundOllama := false
	for _, k := range kinds {
		if k.Kind == "ollama" {
			foundOllama = true
		}
	}
	if !foundOllama {
		t.Fatalf("ollama not in ship kind catalog: %+v", kinds)
	}

	full := `{"id":"test-merge","kind":"openai-compatible","base_url":"https://x.example/v1","models":[{"id":"keep-me","input_per_1k_nano_usd":1000000}]}`
	created := OpenAPIPostJSON[wire.ProviderMeta](t, base, "/v1/providers", nil, full, http.StatusCreated)
	if created.ID != "test-merge" {
		t.Fatalf("created id = %q, want test-merge", created.ID)
	}
	if len(created.Models) != 0 {
		t.Fatalf("effective models must stay empty without live discovery: %+v", created.Models)
	}

	partial := `{"base_url":"https://x2.example/v1"}`
	patched := openAPIPatchJSON[wire.ProviderMeta](t, base, "/v1/providers/{provider_id}",
		map[string]string{"provider_id": "test-merge"}, partial, http.StatusOK)
	if patched.BaseURL != "https://x2.example/v1" {
		t.Fatalf("partial PATCH base_url = %q", patched.BaseURL)
	}

	afterPartial := settingsGetJSON[wire.ProviderListResponse](t, base, "/v1/providers").Providers
	merged := findProvider(afterPartial, "test-merge")
	if merged == nil {
		t.Fatalf("GET after partial PATCH lost the instance: %+v", afterPartial)
	}
	if merged.BaseURL != "https://x2.example/v1" {
		t.Fatalf("GET after partial PATCH base_url = %q", merged.BaseURL)
	}

	credResp := OpenAPIPutJSON[wire.ProviderMeta](t, base, "/v1/providers/{provider_id}/credential",
		map[string]string{"provider_id": "test-merge"}, `{"api_key":"sk-test-1234"}`, http.StatusOK)
	if !credResp.CredentialPresent {
		t.Fatalf("PUT credential should report credential_present: true, got %+v", credResp)
	}

	listAfterCred := settingsGetRaw(t, base, "/v1/providers")
	if strings.Contains(listAfterCred, "sk-test-1234") {
		t.Fatalf("provider list leaked credential value: %s", listAfterCred)
	}
	if strings.Contains(listAfterCred, "\"api_key\"") {
		t.Fatalf("provider list exposed api_key field: %s", listAfterCred)
	}

	OpenAPIDo(t, base, http.MethodDelete, "/v1/providers/{provider_id}/credential",
		map[string]string{"provider_id": "test-merge"}, "", http.StatusNoContent)
	afterDelete := findProvider(settingsGetJSON[wire.ProviderListResponse](t, base, "/v1/providers").Providers, "test-merge")
	if afterDelete == nil || afterDelete.CredentialPresent {
		t.Fatalf("provider credential should be removed after credential DELETE: %+v", afterDelete)
	}

	testSettingsModelPolicy(t, base)
	testSettingsApprovals(t, base)
	testSettingsLimits(t, base, func() settings.SessionLimits {
		resolvedLimits, lookupErr := h.Sessions.Manager.Limits.Effective(t.Context(), &wire.Session{ID: "settings-roundtrip"})
		if lookupErr != nil {
			t.Fatal(lookupErr)
		}
		return resolvedLimits
	})
}

func testSettingsModelPolicy(t *testing.T, base string) {
	t.Helper()
	_ = OpenAPIGetJSON[wire.ModelPolicy](t, base, "/v1/settings/model-policy", nil, http.StatusOK)

	providerID, _ := SeedTestProvider(t, base, false)
	newPolicy := wire.ModelPolicy{
		Coordinator: &wire.ModelRefDTO{ProviderID: providerID, Model: TestProviderModel},
		Lite:        &wire.ModelRefDTO{ProviderID: providerID, Model: TestProviderModel},
		AgentPool: wire.AgentPoolDTO{
			Selection: "round_robin",
			Models: []wire.ModelRefDTO{
				{ProviderID: providerID, Model: TestProviderModel},
			},
		},
	}
	body, err := json.Marshal(newPolicy)
	testutil.FailErr(t, "json.Marshal failed", err)
	putPolicy := SettingsPatchJSON[wire.ModelPolicy](t, base, "/v1/settings/model-policy", string(body), http.StatusOK)
	if putPolicy.Coordinator.Model != TestProviderModel {
		t.Fatalf("PATCH model-policy did not apply: %+v", putPolicy)
	}
	getAfter := settingsGetJSON[wire.ModelPolicy](t, base, "/v1/settings/model-policy")
	if getAfter.Coordinator.Model != TestProviderModel {
		t.Fatalf("GET after PATCH model-policy lost change: %+v", getAfter)
	}

	coordOnly, err := json.Marshal(map[string]any{
		"coordinator": wire.ModelRefDTO{ProviderID: providerID, Model: TestProviderModel},
		"agent_pool": wire.AgentPoolDTO{
			Selection: "round_robin",
			Models:    []wire.ModelRefDTO{{ProviderID: providerID, Model: TestProviderModel}},
		},
	})
	testutil.FailErr(t, "marshal coordinator patch", err)
	patched := SettingsPatchJSON[wire.ModelPolicy](t, base, "/v1/settings/model-policy", string(coordOnly), http.StatusOK)
	if patched.Lite.Model != TestProviderModel {
		t.Fatalf("coordinator patch cleared lite: %+v", patched)
	}

	status, errBody := settingsPatch(t, base, "/v1/settings/model-policy", `{}`)
	if status != http.StatusBadRequest {
		t.Fatalf("empty PATCH model-policy status = %d, want 400; body=%s", status, errBody)
	}
	var errEnv wire.ErrorResponse
	if err := json.Unmarshal(errBody, &errEnv); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if errEnv.Code != "invalid_request" {
		t.Fatalf("empty model-policy error code = %q, want invalid_request", errEnv.Code)
	}
}

func testSettingsApprovals(t *testing.T, base string) {
	t.Helper()
	applied := SettingsPatchJSON[wire.ApprovalConfigResponse](t, base,
		"/v1/settings/approvals",
		`{"rules":[],"approval_posture":"strict"}`, http.StatusOK)
	if applied.ApprovalPosture != "strict" {
		t.Fatalf("patch posture = %q, want strict", applied.ApprovalPosture)
	}
	got := settingsGetJSON[wire.ApprovalConfigResponse](t, base, "/v1/settings/approvals")
	if got.ApprovalPosture != "strict" {
		t.Fatalf("get posture = %q, want strict", got.ApprovalPosture)
	}

	badStatus, badBody := settingsPatch(t, base, "/v1/settings/approvals",
		`{"rules":[],"approval_posture":"careful"}`)
	if badStatus != http.StatusBadRequest {
		t.Fatalf("invalid posture PATCH status = %d, want 400; body=%s", badStatus, badBody)
	}
}

// testSettingsLimits checks the settings responses against dispatch, the limits a
// session without a project or pinned model runs under.
func testSettingsLimits(t *testing.T, base string, dispatch func() settings.SessionLimits) {
	t.Helper()
	limits := settingsGetJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits")
	derived := dispatch()
	if limits.MaxToolResultBytes != derived.MaxToolResultBytes || limits.MaxCoordinatorLoopCycles != derived.MaxCoordinatorLoopCycles {
		t.Fatalf("GET limits = %+v, dispatch resolves %+v", limits, derived)
	}
	newLimit := wire.SettingsLimitsPatch{MaxIterations: new(limits.MaxIterations + 5)}
	bodyL, err := json.Marshal(newLimit)
	testutil.FailErr(t, "marshal limits", err)
	putLimits := SettingsPatchJSON[wire.SettingsLimitsResponse](t, base,
		"/v1/settings/limits", string(bodyL), http.StatusOK)
	if putLimits.MaxIterations != *newLimit.MaxIterations {
		t.Fatalf("PATCH limits did not apply: %+v", putLimits)
	}
	getLimits := settingsGetJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits")
	if getLimits.MaxIterations != *newLimit.MaxIterations {
		t.Fatalf("GET after PATCH limits lost change: %+v", getLimits)
	}
	if getLimits.MaxToolResultBytes != limits.MaxToolResultBytes || getLimits.SpendWarningRatio != limits.SpendWarningRatio {
		t.Fatalf("partial patch changed omitted limits: before=%+v after=%+v", limits, getLimits)
	}
	empty := SettingsPatchJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits", `{}`, http.StatusOK)
	if empty.MaxIterations != getLimits.MaxIterations {
		t.Fatalf("empty patch changed limit: %+v", empty)
	}
	derivedCycles := derived.MaxCoordinatorLoopCycles
	pinned := SettingsPatchJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits", `{"max_coordinator_loop_cycles":7}`, http.StatusOK)
	if pinned.MaxCoordinatorLoopCycles != 7 || pinned.MaxIterations != getLimits.MaxIterations {
		t.Fatalf("positive loop cycles did not apply or changed an unrelated limit: %+v", pinned)
	}
	if got := settingsGetJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits"); got.MaxCoordinatorLoopCycles != 7 {
		t.Fatalf("GET after positive loop cycles = %+v", got)
	}
	if got := dispatch().MaxCoordinatorLoopCycles; got != 7 {
		t.Fatalf("dispatch loop cycles after positive override = %d, want 7", got)
	}
	zero := SettingsPatchJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits", `{"max_coordinator_loop_cycles":0}`, http.StatusOK)
	if zero.MaxCoordinatorLoopCycles != derivedCycles || zero.MaxIterations != getLimits.MaxIterations {
		t.Fatalf("explicit zero did not restore derived cycles %d or changed an unrelated limit: %+v", derivedCycles, zero)
	}
	if got := settingsGetJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits"); got.MaxCoordinatorLoopCycles != zero.MaxCoordinatorLoopCycles || got.MaxIterations != zero.MaxIterations {
		t.Fatalf("GET after explicit zero differs from PATCH: get=%+v patch=%+v", got, zero)
	}
	reset := SettingsPatchJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits", `{"max_iterations":null}`, http.StatusOK)
	if reset.MaxIterations != limits.MaxIterations || reset.MaxCoordinatorLoopCycles != derivedCycles {
		t.Fatalf("null reset did not restore default and keep derived cycles: %+v", reset)
	}
	capped := SettingsPatchJSON[wire.SettingsLimitsResponse](t, base, "/v1/settings/limits",
		fmt.Sprintf(`{"max_tool_result_bytes":%d}`, derived.MaxToolResultBytes+1), http.StatusOK)
	if capped.MaxToolResultBytes != derived.MaxToolResultBytes {
		t.Fatalf("override above the derived ceiling %d was exposed: %+v", derived.MaxToolResultBytes, capped)
	}
	if got := dispatch().MaxToolResultBytes; got != capped.MaxToolResultBytes {
		t.Fatalf("dispatch tool result bytes after capped override = %d, response %d", got, capped.MaxToolResultBytes)
	}
}

func findProvider(list []wire.ProviderMeta, id string) *wire.ProviderMeta {
	for i := range list {
		if list[i].ID == id {
			return &list[i]
		}
	}
	return nil
}

func settingsGetRaw(t *testing.T, base, path string) string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
	testutil.FailErr(t, "http.NewRequest failed", err)
	req.Header.Set("Authorization", fixtureAuthorization())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d body = %s", path, resp.StatusCode, body)
	}
	return string(body)
}

func settingsGetJSON[T any](t *testing.T, base, path string) T {
	t.Helper()
	body := settingsGetRaw(t, base, path)
	var v T
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("decode GET %s: %v body=%s", path, err, body)
	}
	return v
}

func settingsControlsBase(t *testing.T) string {
	t.Helper()
	h := wiring.BuildForTest(t)
	httpSrv := httptest.NewServer(h.Server)
	t.Cleanup(httpSrv.Close)
	return httpSrv.URL
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	testutil.FailErr(t, "encode request body", err)
	return string(raw)
}

func TestProviderSettingsSurvivePartialUpdatesE2E(t *testing.T) {
	// Bedrock's ambient chain must not read machine AWS files or reach EC2 metadata.
	awsDir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", awsDir+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", awsDir+"/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_PROFILE", "")
	base := settingsControlsBase(t)
	const providerPath = "/v1/providers/{provider_id}"
	update := func(id string, req wire.UpdateProviderRequest) wire.ProviderMeta {
		t.Helper()
		return openAPIPatchJSON[wire.ProviderMeta](t, base, providerPath, map[string]string{"provider_id": id},
			mustJSON(t, req), http.StatusOK)
	}

	const azureID, bedrockID = "settings-azure-fixture", "settings-bedrock-fixture"
	models := []wire.ProviderModelConfig{{ID: "fixture-deployment", PricedAs: "fixture-model"}}
	OpenAPIPostJSON[wire.ProviderMeta](t, base, "/v1/providers", nil, mustJSON(t, wire.CreateProviderRequest{
		ID: azureID, Kind: "azure", Label: "Deployment fixture", BaseURL: "https://fixture.openai.azure.com", Models: models,
	}), http.StatusCreated)
	azure := update(azureID, wire.UpdateProviderRequest{Label: new("Renamed deployment fixture")})
	if len(azure.ConfiguredModels) != len(models) ||
		azure.ConfiguredModels[0].ID != models[0].ID || azure.ConfiguredModels[0].PricedAs != models[0].PricedAs {
		t.Fatalf("label update lost deployment rows: configured_models = %+v, want %+v", azure.ConfiguredModels, models)
	}

	OpenAPIPostJSON[wire.ProviderMeta](t, base, "/v1/providers", nil, mustJSON(t, wire.CreateProviderRequest{
		ID: bedrockID, Kind: "bedrock", Label: "Credential mode fixture", BaseURL: "us-east-1", RequiresAPIKey: new(true),
	}), http.StatusCreated)
	for _, required := range []bool{false, true} {
		update(bedrockID, wire.UpdateProviderRequest{RequiresAPIKey: new(required)})
		provider := update(bedrockID, wire.UpdateProviderRequest{Label: new("Retained credential mode")})
		if provider.RequiresAPIKey != required {
			t.Fatalf("label update changed requires_api_key: got %t, want %t", provider.RequiresAPIKey, required)
		}
		if provider.AmbientAuth != "aws-sdk-chain" {
			t.Fatalf("ambient_auth = %q, want aws-sdk-chain", provider.AmbientAuth)
		}
	}

	for _, id := range []string{azureID, bedrockID} {
		OpenAPIDo(t, base, http.MethodDelete, providerPath, map[string]string{"provider_id": id}, "", http.StatusNoContent)
	}
}

func TestDetectionPackEnableSettingRetainedE2E(t *testing.T) {
	base := settingsControlsBase(t)
	read := func() wire.DetectionPackList {
		t.Helper()
		return OpenAPIGetJSON[wire.DetectionPackList](t, base, "/v1/detection-packs", nil, http.StatusOK)
	}
	original := read()
	if len(original.Packs) == 0 {
		t.Fatal("detection catalog lists no packs")
	}
	for _, pack := range original.Packs {
		path := map[string]string{"pack_id": pack.ID}
		for _, enabled := range []bool{false, true, pack.Enabled} {
			OpenAPIDo(t, base, http.MethodPatch, "/v1/detection-packs/{pack_id}", path,
				mustJSON(t, wire.UpdateDetectionPackRequest{Enabled: new(enabled)}), http.StatusOK)
			packs := read().Packs
			i := slices.IndexFunc(packs, func(p wire.DetectionPack) bool { return p.ID == pack.ID })
			if i < 0 {
				t.Fatalf("%s: pack missing after PATCH enabled=%t", pack.ID, enabled)
			}
			if got := packs[i].Enabled; got != enabled {
				t.Fatalf("%s: enabled = %t after PATCH enabled=%t", pack.ID, got, enabled)
			}
		}
	}
}
