package llm

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/testutil"
)

type thinkingCaptureProvider struct {
	calls []modelcall.CompletionRequest
}

type budgetThinkingProvider struct{ thinkingCaptureProvider }

func (p *budgetThinkingProvider) Profile() providerprofile.Profile {
	profile := providerprofile.Anthropic()
	profile.Discovery = providerprofile.DiscoveryNone
	return profile
}

func TestRequestPlanningPreservesFrozenThinkingBudget(t *testing.T) {
	capture := &budgetThinkingProvider{}
	model := modelinfo.Entry{ID: "m", MaxTokens: 16384, ContextLength: 32768, ThinkStyle: "budget_tokens",
		Thinking: &modelinfo.ThinkingCapabilities{State: "supported", Budget: &modelinfo.ThinkingBudgetRange{Min: 1024}}}
	reg := newTestRegistry()
	reg.discovery = discovery.NewCache(nil, nil)
	reg.discovery.Put(discoveryCacheKey("p", capture.Profile(), "", ""), []modelinfo.Entry{{ID: "m", Untyped: true}}, nil)
	reg.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:  map[string]modelcall.Provider{"p": capture},
		Entries:    map[string]CatalogEntry{"p": {ID: "p", Kind: "openai-compatible", Models: []modelinfo.Entry{model}}},
		Configured: map[string]bool{"p": true},
	}))
	ctx := WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{ProviderID: "p", Model: "m", Mode: "fixed", BudgetTokens: new(4096)}}})
	_, err := (&thinkingPolicyProvider{Provider: capture, registry: reg}).prepare(ctx, modelcall.CompletionRequest{Model: "m"}, nil)
	testutil.FailErr(t, "resolve frozen thinking allocation", err)
	budget := reg.RequestBudget(ctx, "p", modelcall.CompletionRequest{Model: "m"})
	if budget.MinimumOutput != 4097 || len(capture.calls) != 0 {
		t.Fatalf("planning changed the frozen thinking allocation or dispatched inference: %+v", budget)
	}
}

func (p *thinkingCaptureProvider) ID() string { return "p" }
func (p *thinkingCaptureProvider) Models() []modelcall.ModelInfo {
	return []modelcall.ModelInfo{{ID: "m"}}
}
func (p *thinkingCaptureProvider) Profile() providerprofile.Profile {
	profile := providerprofile.OpenAI()
	profile.Discovery = providerprofile.DiscoveryNone
	return profile
}
func (p *thinkingCaptureProvider) Complete(_ context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	p.calls = append(p.calls, req)
	return &modelcall.Completion{Content: "done"}, nil
}
func (p *thinkingCaptureProvider) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	p.calls = append(p.calls, req)
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{Content: "done", Done: true}
	close(ch)
	return ch, nil
}

func TestRegistryThinkingBoundaryCompleteStreamAndApplication(t *testing.T) {
	capture := &thinkingCaptureProvider{}
	model := modelinfo.Entry{ID: "m", ThinkStyle: "effort_levels", Thinking: &modelinfo.ThinkingCapabilities{State: "supported", Efforts: []string{"high"}}}
	reg := newTestRegistry()
	reg.discovery = discovery.NewCache(nil, nil)
	reg.discovery.Put(discoveryCacheKey("p", capture.Profile(), "", ""), []modelinfo.Entry{{ID: "m", Untyped: true}}, nil)
	snapshot := newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:  map[string]modelcall.Provider{"p": capture},
		Entries:    map[string]CatalogEntry{"p": {ID: "p", Kind: "openai-compatible", Models: []modelinfo.Entry{model}}},
		Configured: map[string]bool{"p": true},
	})
	reg.snapshot.Store(snapshot)
	policy := ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{ProviderID: "p", Model: "m", Mode: "fixed", Effort: "high"}}}
	reg.thinkingPolicy.Store(newPolicyFixture(t, policy))
	provider := reg.decorateProvider(snapshot, capture)
	_, err := provider.Complete(t.Context(), modelcall.CompletionRequest{Model: "m", Think: modelcall.ThinkOff, Composition: modelcall.CompositionHostUtility})
	testutil.FailErr(t, "complete with device override", err)
	stream, err := provider.Stream(t.Context(), modelcall.CompletionRequest{Model: "m", Think: modelcall.ThinkLow})
	testutil.FailErr(t, "stream with device override", err)
	for range stream {
	}
	if len(capture.calls) != 2 {
		t.Fatalf("calls=%d", len(capture.calls))
	}
	for _, req := range capture.calls {
		if req.ThinkingOverride == nil || req.ThinkingOverride.Effort != "high" {
			t.Fatal("provider boundary lost fixed effort")
		}
	}
	ctx := WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{ProviderID: "p", Model: "m", Mode: "application"}}})
	_, err = provider.Complete(ctx, modelcall.CompletionRequest{Model: "m", Think: modelcall.ThinkLow})
	testutil.FailErr(t, "project application behavior", err)
	last := capture.calls[len(capture.calls)-1]
	if last.ThinkingOverride != nil || last.Think != modelcall.ThinkLow {
		t.Fatal("project did not restore application behavior")
	}
	// An explicit empty snapshot freezes absence of overrides for the turn.
	_, err = provider.Complete(WithThinkingPolicy(t.Context(), ModelPolicy{}), modelcall.CompletionRequest{Model: "m"})
	testutil.FailErr(t, "empty turn snapshot", err)
	if capture.calls[len(capture.calls)-1].ThinkingOverride != nil {
		t.Fatal("device policy leaked into frozen turn")
	}
}

func TestRegistryRejectsStaleThinkingBeforeSending(t *testing.T) {
	capture := &thinkingCaptureProvider{}
	reg := newTestRegistry()
	reg.discovery = discovery.NewCache(nil, nil)
	snapshot := newProviderRegistrySnapshot(providerRegistrySnapshotInput{Providers: map[string]modelcall.Provider{"p": capture}})
	reg.snapshot.Store(snapshot)
	provider := reg.decorateProvider(snapshot, capture)
	ctx := WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{ProviderID: "p", Model: "gone", Mode: "fixed", Effort: "high"}}})
	for _, stream := range []bool{false, true} {
		var err error
		if stream {
			_, err = provider.Stream(ctx, modelcall.CompletionRequest{Model: "gone"})
		} else {
			_, err = provider.Complete(ctx, modelcall.CompletionRequest{Model: "gone"})
		}
		var rejected *ThinkingOverrideError
		if !errors.As(err, &rejected) {
			t.Fatalf("stream=%v: untyped failure: %v", stream, err)
		}
	}
	if len(capture.calls) != 0 {
		t.Fatal("invalid override spent an inference call")
	}
}

func TestOfflineRenderUsesServingThinkingPolicy(t *testing.T) {
	catalog := mustCatalogCloneShipToLocal(t, `providers:
  - id: student
    kind: openai-compatible
    base_url: http://127.0.0.1:9/v1
    api_key_env: ""
    models:
      - id: e4b
        thinking: {state: supported, efforts: [low]}
`+MinimalShipHTTPRetryYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credentials.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "create render registry", err)
	// A teacher's prepared native override must not cross the serving boundary.
	req := modelcall.CompletionRequest{Think: modelcall.ThinkHigh, ThinkingOverride: &modelcall.ThinkingOverride{Mode: "fixed", Effort: "high"}}
	student := modelcall.ThinkingOverride{ProviderID: "student", Model: "e4b", Mode: "fixed", Effort: "low"}
	registry.thinkingPolicy.Store(newPolicyFixture(t, ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{student}}))
	_, body, err := registry.RenderRequest(t.Context(), "student", "e4b", req)
	testutil.FailErr(t, "render student policy without contacting server", err)
	var wire map[string]any
	testutil.FailErr(t, "decode student render", json.Unmarshal(body, &wire))
	if wire["reasoning_effort"] != "low" {
		t.Fatalf("student policy lost: %s", body)
	}
	ctx := WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{ProviderID: "student", Model: "e4b", Mode: "application"}}})
	_, body, err = registry.RenderRequest(ctx, "student", "e4b", req)
	testutil.FailErr(t, "render application policy", err)
	testutil.FailErr(t, "decode application render", json.Unmarshal(body, &wire))
	if wire["reasoning_effort"] != "high" {
		t.Fatalf("application effort lost: %s", body)
	}
	student.Effort = "unsupported"
	ctx = WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{student}})
	if _, _, err = registry.RenderRequest(ctx, "student", "e4b", req); err == nil {
		t.Fatal("unsupported serving override rendered")
	}
}

func TestAdaptiveCatalogRulesDisplaySummarizedAndFiveControls(t *testing.T) {
	rules := bundledThinkingRules(t)
	withThinkingRules(t, rules)

	adaptiveCount := 0
	for _, rule := range rules {
		if rule.Style != string(modelinfo.ThinkStyleAdaptive) {
			continue
		}
		for _, model := range slices.Concat(rule.Models, rule.Prefixes) {
			adaptiveCount++
			p := anthropic.New("anthropic", "https://api.anthropic.com/v1", "k", []modelinfo.Entry{{ID: model}})
			appReq := p.Prepare(modelcall.CompletionRequest{Model: model, Think: modelcall.ThinkMedium}, false)
			if appReq.Thinking == nil || appReq.Thinking.Type != "adaptive" || appReq.Thinking.Display != "summarized" {
				t.Fatalf("%s application request thinking = %+v, want adaptive/summarized", model, appReq.Thinking)
			}
			fixedReq := p.Prepare(modelcall.CompletionRequest{
				Model:            model,
				ThinkingOverride: &modelcall.ThinkingOverride{Mode: "fixed", Effort: "high"},
			}, false)
			if fixedReq.Thinking == nil || fixedReq.Thinking.Type != "adaptive" || fixedReq.Thinking.Display != "summarized" {
				t.Fatalf("%s fixed override thinking = %+v, want adaptive/summarized", model, fixedReq.Thinking)
			}
		}
	}
	if adaptiveCount == 0 {
		t.Fatal("no adaptive thinking rules found in bundled catalog")
	}

	wantEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	profile := providerprofile.Anthropic()
	for _, tc := range []struct {
		model         string
		alwaysOn      bool
		defaultOn     bool
		canDisable    bool
		defaultEffort string
	}{
		{model: "claude-opus-5-5", alwaysOn: true, defaultOn: true, canDisable: false, defaultEffort: "medium"},
		{model: "claude-sonnet-5-5", alwaysOn: true, defaultOn: true, canDisable: false, defaultEffort: "high"},
		{model: "claude-opus-5", alwaysOn: false, defaultOn: false, canDisable: true, defaultEffort: "high"},
		{model: "claude-sonnet-5", alwaysOn: false, defaultOn: true, canDisable: true, defaultEffort: "high"},
	} {
		entry := modelinfo.Entry{ID: tc.model}
		mt := modelcall.ResolveModelThinking(profile, entry, tc.model)
		if mt.Style != modelinfo.ThinkStyleAdaptive || mt.ContinuationPolicy != modelinfo.ContinuationPolicyRequireFields ||
			mt.AlwaysOn != tc.alwaysOn || mt.DefaultOn != tc.defaultOn {
			t.Fatalf("%s model thinking = %+v", tc.model, mt)
		}
		caps := modelcall.ResolveThinkingCapabilities(profile, entry, tc.model)
		if caps.State != "supported" || caps.CanDisable != tc.canDisable || caps.DefaultEffort != tc.defaultEffort || !slices.Equal(caps.Efforts, wantEfforts) {
			t.Fatalf("%s capabilities = %+v", tc.model, caps)
		}
	}

	// claude-opus-5 and claude-sonnet-5 retain their disable controls.
	p := anthropic.New("anthropic", "https://api.anthropic.com/v1", "k", []modelinfo.Entry{
		{ID: "claude-opus-5"},
		{ID: "claude-sonnet-5"},
	})
	opusOff := p.Prepare(modelcall.CompletionRequest{Model: "claude-opus-5", Think: modelcall.ThinkOff}, false)
	if opusOff.Thinking != nil || opusOff.OutputConfig != nil {
		t.Fatalf("claude-opus-5 ThinkOff = %+v / %+v, want omitted", opusOff.Thinking, opusOff.OutputConfig)
	}
	sonnetOff := p.Prepare(modelcall.CompletionRequest{Model: "claude-sonnet-5", Think: modelcall.ThinkOff}, false)
	if sonnetOff.Thinking == nil || sonnetOff.Thinking.Type != "disabled" || sonnetOff.OutputConfig != nil {
		t.Fatalf("claude-sonnet-5 ThinkOff = %+v / %+v, want disabled", sonnetOff.Thinking, sonnetOff.OutputConfig)
	}
}

func TestAlwaysOnCatalogRulesRejectDisabledOverrideOnRequestPath(t *testing.T) {
	rules := bundledThinkingRules(t)
	withThinkingRules(t, rules)

	var entries []modelinfo.Entry
	seen := make(map[string]bool)
	var alwaysOnModels []string
	for _, rule := range rules {
		if !rule.AlwaysOn {
			continue
		}
		for _, model := range slices.Concat(rule.Models, rule.Prefixes) {
			if seen[model] {
				continue
			}
			seen[model] = true
			alwaysOnModels = append(alwaysOnModels, model)
			entries = append(entries, modelinfo.Entry{ID: model})
		}
	}
	if !seen["claude-opus-5-5"] || !seen["claude-sonnet-5-5"] {
		t.Fatalf("bundled always_on rules missing 5.5 models: opus=%v sonnet=%v", seen["claude-opus-5-5"], seen["claude-sonnet-5-5"])
	}
	entries = append(entries, modelinfo.Entry{ID: "claude-opus-5"})
	discovered := make([]modelinfo.Entry, len(entries))
	for i, e := range entries {
		discovered[i] = modelinfo.Entry{ID: e.ID, Untyped: true}
	}

	capture := &budgetThinkingProvider{}
	reg := newTestRegistry()
	reg.discovery = discovery.NewCache(nil, nil)
	reg.discovery.Put(discoveryCacheKey("p", capture.Profile(), "", ""), discovered, nil)
	snapshot := newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:  map[string]modelcall.Provider{"p": capture},
		Entries:    map[string]CatalogEntry{"p": {ID: "p", Kind: "anthropic", Models: entries}},
		Configured: map[string]bool{"p": true},
	})
	reg.snapshot.Store(snapshot)
	provider := reg.decorateProvider(snapshot, capture)

	off := false
	for _, model := range alwaysOnModels {
		if _, found := reg.thinkingModelEntry(t.Context(), "p", model); !found {
			t.Fatalf("fixture model %s missing from registry", model)
		}
		ctx := WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{
			ProviderID: "p", Model: model, Mode: "fixed", Enabled: &off,
		}}})
		for _, stream := range []bool{false, true} {
			var err error
			if stream {
				_, err = provider.Stream(ctx, modelcall.CompletionRequest{Model: model})
			} else {
				_, err = provider.Complete(ctx, modelcall.CompletionRequest{Model: model})
			}
			var rejected *ThinkingOverrideError
			if !errors.As(err, &rejected) {
				t.Fatalf("model=%s stream=%v: error = %v, want *ThinkingOverrideError", model, stream, err)
			}
			if rejected.ProviderID != "p" || rejected.Model != model || rejected.Reason == "the configured model is unavailable" {
				t.Fatalf("model=%s stream=%v: rejected = %+v, want catalog rejection for p/%s", model, stream, rejected, model)
			}
		}
	}
	if len(capture.calls) != 0 {
		t.Fatalf("adapter received %d calls for always_on disabled overrides, want 0", len(capture.calls))
	}

	// The same thinking-off override for claude-opus-5 passes through the request path.
	opusCtx := WithThinkingPolicy(t.Context(), ModelPolicy{ThinkingOverrides: []modelcall.ThinkingOverride{{
		ProviderID: "p", Model: "claude-opus-5", Mode: "fixed", Enabled: &off,
	}}})
	_, err := provider.Complete(opusCtx, modelcall.CompletionRequest{Model: "claude-opus-5"})
	testutil.FailErr(t, "complete claude-opus-5 with disabled override", err)
	streamCh, err := provider.Stream(opusCtx, modelcall.CompletionRequest{Model: "claude-opus-5"})
	testutil.FailErr(t, "stream claude-opus-5 with disabled override", err)
	for range streamCh {
	}
	if len(capture.calls) != 2 {
		t.Fatalf("claude-opus-5 calls = %d, want 2", len(capture.calls))
	}
	for _, req := range capture.calls {
		if req.ThinkingOverride == nil || req.ThinkingOverride.Enabled == nil || *req.ThinkingOverride.Enabled {
			t.Fatalf("claude-opus-5 lost disabled override: %+v", req.ThinkingOverride)
		}
	}
}

func TestSettingsRefuseAndFlagDisabledOverrideForFiveFiveModels(t *testing.T) {
	withThinkingRules(t, bundledThinkingRules(t))

	models := []modelinfo.Entry{
		{ID: "claude-opus-5-5"},
		{ID: "claude-sonnet-5-5"},
		{ID: "claude-opus-5"},
	}
	discovered := []modelinfo.Entry{
		{ID: "claude-opus-5-5", Untyped: true},
		{ID: "claude-sonnet-5-5", Untyped: true},
		{ID: "claude-opus-5", Untyped: true},
	}
	capture := &budgetThinkingProvider{}
	reg := newTestRegistry()
	reg.discovery = discovery.NewCache(nil, nil)
	reg.discovery.Put(discoveryCacheKey("p", capture.Profile(), "", ""), discovered, nil)
	snapshot := newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:  map[string]modelcall.Provider{"p": capture},
		Entries:    map[string]CatalogEntry{"p": {ID: "p", Kind: "anthropic", Models: models}},
		Configured: map[string]bool{"p": true},
	})
	reg.snapshot.Store(snapshot)

	store, err := NewPolicyStoreAt(filepath.Join(t.TempDir(), "model-policy.yaml"))
	testutil.FailErr(t, "create policy store", err)
	service := &Service{Policy: store, Registry: reg}

	off := false
	for _, model := range []string{"claude-opus-5-5", "claude-sonnet-5-5"} {
		overrides := []modelcall.ThinkingOverride{{ProviderID: "p", Model: model, Mode: "fixed", Enabled: &off}}
		err := service.ApplyModelPolicy(t.Context(), SettingsScopeGlobal, "", ModelPolicyPatch{ThinkingOverrides: &overrides})
		var rejected *ThinkingOverrideError
		if !errors.As(err, &rejected) || rejected.ProviderID != "p" || rejected.Model != model {
			t.Fatalf("ApplyModelPolicy(%s) = %v, want *ThinkingOverrideError naming p/%s", model, err, model)
		}
	}

	// Simulate existing saved thinking-off overrides loaded from disk.
	saved := []modelcall.ThinkingOverride{
		{ProviderID: "p", Model: "claude-opus-5-5", Mode: "fixed", Enabled: &off},
		{ProviderID: "p", Model: "claude-sonnet-5-5", Mode: "fixed", Enabled: &off},
	}
	testutil.FailErr(t, "persist legacy overrides", store.PutGlobal(ModelPolicy{ThinkingOverrides: saved}))

	listed := reg.List(t.Context())
	if len(listed) != 1 {
		t.Fatalf("listed providers = %d, want 1", len(listed))
	}
	byID := make(map[string]modelinfo.ThinkingCapabilities, len(listed[0].Models))
	for _, m := range listed[0].Models {
		byID[m.ID] = modelinfo.ThinkingCapabilities{
			State:         m.Thinking.State,
			Efforts:       m.Thinking.Efforts,
			CanEnable:     m.Thinking.CanEnable,
			CanDisable:    m.Thinking.CanDisable,
			DefaultEffort: m.Thinking.DefaultEffort,
			Source:        m.Thinking.Source,
		}
	}
	loaded := mustPolicy(t, store, SettingsScopeGlobal, "")
	if len(loaded.ThinkingOverrides) != len(saved) {
		t.Fatalf("loaded thinking overrides = %d, want %d", len(loaded.ThinkingOverrides), len(saved))
	}
	for _, override := range loaded.ThinkingOverrides {
		caps, ok := byID[override.Model]
		if !ok || caps.State != "supported" || caps.CanDisable {
			t.Fatalf("settings projection for %s = %+v, want supported with CanDisable=false", override.Model, caps)
		}
		if err := acceptsThinkingCapabilities(caps, override); err == nil {
			t.Fatalf("saved override for %s accepted against projected capabilities %+v", override.Model, caps)
		}
	}

	// claude-opus-5 accepts a new thinking-off override and projects CanDisable=true.
	if !byID["claude-opus-5"].CanDisable {
		t.Fatalf("claude-opus-5 CanDisable = false, want true")
	}
	opusOverride := []modelcall.ThinkingOverride{{ProviderID: "p", Model: "claude-opus-5", Mode: "fixed", Enabled: &off}}
	testutil.FailErr(t, "save claude-opus-5 disabled override", service.ApplyModelPolicy(t.Context(), SettingsScopeGlobal, "", ModelPolicyPatch{ThinkingOverrides: &opusOverride}))
}
