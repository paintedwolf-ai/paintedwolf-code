package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	providercredentials "github.com/lycaon/lycaon/internal/llm/credentials"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/modelfeed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
)

func TestMergeBedrockInferenceProfilesExposesOnlyCallableProfileIDs(t *testing.T) {
	feed := []modelinfo.Entry{
		{ID: "anthropic.claude-3-5-sonnet", MaxTokens: 8192, Capabilities: modelinfo.ModelCapabilities{
			Chat:  modelinfo.Evidence(modelinfo.CapabilitySupported, "models.dev"),
			Tools: modelinfo.Evidence(modelinfo.CapabilitySupported, "models.dev"),
		}},
		{ID: "unavailable.foundation-model", Capabilities: modelinfo.ModelCapabilities{
			Chat: modelinfo.Evidence(modelinfo.CapabilitySupported, "models.dev"),
		}},
	}
	discovered := []modelinfo.Entry{{
		ID: "us.anthropic.claude-3-5-sonnet", PricedAs: "anthropic.claude-3-5-sonnet",
	}}
	got := mergeInferenceProfiles("bedrock", nil, discovered, feed)
	if len(got) != 1 || got[0].ID != "us.anthropic.claude-3-5-sonnet" {
		t.Fatalf("models = %+v", got)
	}
	if got[0].PricedAs != "anthropic.claude-3-5-sonnet" ||
		!modelinfo.Supported(got[0].EffectiveCapabilities().Tools) {
		t.Fatalf("profile metadata = %+v", got[0])
	}
	if got[0].MaxTokens != 8192 {
		t.Fatalf("MaxTokens = %d, want the routed foundation model's output ceiling", got[0].MaxTokens)
	}
}

func TestMergeBedrockInferenceProfilesDropsUnverifiedFoundationModel(t *testing.T) {
	got := mergeInferenceProfiles("bedrock", nil, []modelinfo.Entry{{
		ID: "custom-profile", PricedAs: "unknown.foundation-model",
	}}, nil)
	if len(got) != 0 {
		t.Fatalf("unverified profiles = %+v", got)
	}
}

func TestRegistrySnapshotRejectsStaleConnectivityPublication(t *testing.T) {
	registry := newTestRegistry()
	oldProvider := openaicompat.New("provider", "https://old.example/v1", "old-key", []modelinfo.Entry{{ID: "old"}})
	oldSnapshot := newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:        map[string]modelcall.Provider{"provider": oldProvider},
		Entries:          map[string]CatalogEntry{"provider": {ID: "provider", BaseURL: "https://old.example/v1"}},
		CredentialValues: map[string]string{"provider": "old-key"},
		CredentialStored: map[string]bool{"provider": true},
		Configured:       map[string]bool{"provider": true},
	})
	registry.snapshot.Store(oldSnapshot)

	newProvider := openaicompat.New("provider", "https://new.example/v1", "new-key", []modelinfo.Entry{{ID: "new"}})
	newSnapshot := newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:        map[string]modelcall.Provider{"provider": newProvider},
		Entries:          map[string]CatalogEntry{"provider": {ID: "provider", BaseURL: "https://new.example/v1"}},
		CredentialValues: map[string]string{"provider": "new-key"},
		CredentialStored: map[string]bool{"provider": true},
		Configured:       map[string]bool{"provider": true},
	})
	registry.snapshot.Store(newSnapshot)

	registry.publishConnectivityResult(oldSnapshot, "provider", []modelinfo.Entry{{ID: "stale"}})
	current := registry.snapshot.Load()
	if current != newSnapshot {
		t.Fatal("a stale connectivity result replaced the current provider generation")
	}
	if _, exists := current.observations["provider"]; exists {
		t.Fatal("a stale connectivity result authenticated the current credential")
	}
	if got := current.providers["provider"].Models(); len(got) != 1 || got[0].ID != "new" {
		t.Fatalf("current provider models = %+v, want new generation unchanged", got)
	}
}

func TestDiscoveryCacheKeySeparatesProviderGenerations(t *testing.T) {
	profile := providerprofile.Default()
	oldKey := discoveryCacheKey("provider", profile, "https://old.example/v1", "key-a")
	for name, key := range map[string]string{
		"endpoint":   discoveryCacheKey("provider", profile, "https://new.example/v1", "key-a"),
		"credential": discoveryCacheKey("provider", profile, "https://old.example/v1", "key-b"),
	} {
		if key == oldKey {
			t.Fatalf("%s change reused the prior discovery cache generation", name)
		}
	}
}

func TestModelEntryCloneOwnsNestedCapabilityEvidence(t *testing.T) {
	original := []modelinfo.Entry{{
		ID: "model",
		Capabilities: modelinfo.ModelCapabilities{
			Tools: modelinfo.CapabilityEvidence{State: modelinfo.CapabilitySupported, Sources: []string{"catalog"}},
		},
	}}
	cloned := modelinfo.CloneEntries(original)
	cloned[0].Capabilities.Tools.Sources[0] = "discovery"
	if got := original[0].Capabilities.Tools.Sources[0]; got != "catalog" {
		t.Fatalf("source mutation escaped clone: %q", got)
	}
}

func TestModelAssignmentDiscoveryFailure(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(upstream.Close)
	catalog := mustCatalogCloneShipToLocal(t, `providers:
  - id: cloud
    kind: openai
    base_url: `+upstream.URL+`
    api_key_env: ""
    models: []
`+MinimalShipHTTPRetryYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credentials.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "create registry", err)
	service := &Service{Catalog: catalog, Registry: registry}
	ref := ModelRef{ProviderID: "cloud", Model: "candidate"}
	err = service.ValidateModelRef(t.Context(), ref, PolicySlotCoordinator)
	var unavailable *ModelCatalogUnavailableError
	if !errors.As(err, &unavailable) || unavailable.ProviderID != ref.ProviderID || unavailable.Model != ref.Model {
		t.Fatalf("assignment error = %v, want catalog unavailable for exact model", err)
	}
	if unavailable.Cause == nil || !errors.Is(err, unavailable.Cause) {
		t.Fatal("discovery cause was lost")
	}

	feed, err := modelfeed.New(modelfeed.Options{
		CacheDir: t.TempDir(),
		GetBytes: func(context.Context, string) ([]byte, error) {
			return []byte(`{"openai":{"id":"openai","models":{"candidate":{"id":"candidate","tool_call":true,"modalities":{"input":["text"],"output":["text"]}}}}}`), nil
		},
	})
	testutil.FailErr(t, "create fixture feed", err)
	_, err = feed.Refresh(t.Context())
	testutil.FailErr(t, "refresh fixture feed", err)
	registry.SetModelFeed(t.Context(), feed)
	testutil.FailErr(t, "assign known model despite failed discovery", service.ValidateModelRef(t.Context(), ref, PolicySlotCoordinator))
	registry.roleExclusions = RoleExclusions{Rules: []RoleExclusion{{
		Providers: []string{"openai"}, Models: []string{ref.Model}, Roles: []string{PolicySlotLite}, Reason: "Restricted by catalog.",
	}}}
	var excluded *ModelAssignmentError
	if err := service.ValidateModelRef(t.Context(), ref, PolicySlotLite); !errors.As(err, &excluded) || excluded.Code != "role_excluded" || excluded.Role != PolicySlotLite {
		t.Fatalf("role exclusion lost: %v", err)
	}
	ref.Model = "absent-from-feed"
	if err = service.ValidateModelRef(t.Context(), ref, PolicySlotCoordinator); !errors.As(err, &unavailable) {
		t.Fatalf("missing model with failed discovery = %v, want unavailable", err)
	}
	store, err := NewPolicyStoreAt(filepath.Join(t.TempDir(), "model-policy.yaml"))
	testutil.FailErr(t, "create policy store", err)
	service.Policy = store
	unavailableLite := ref
	candidate := ModelRef{ProviderID: "cloud", Model: "candidate"}
	testutil.FailErr(t, "seed unavailable summarizer", store.Update(SettingsScopeGlobal, "", testutil.SetTo(ModelPolicy{
		Coordinator: candidate,
		Lite:        unavailableLite,
		AgentPool:   AgentPool{Selection: PoolSelectionRandom, Models: []ModelRef{unavailableLite}},
	})))
	project := t.TempDir()
	testutil.FailErr(t, "change a project default while the inherited summarizer is unavailable",
		service.ApplyModelPolicy(t.Context(), SettingsScopeProject, project, ModelPolicyPatch{Coordinator: &candidate}))
	policy, err := store.Overlay(SettingsScopeProject, project)
	testutil.FailErr(t, "read project assignment", err)
	if policy.Coordinator != candidate || modelRefSet(policy.Lite) {
		t.Fatalf("project policy changed unrelated assignments: %+v", policy)
	}
	effective := mustPolicy(t, store, SettingsScopeProject, project)
	if effective.Lite != unavailableLite || effective.AgentPool.Selection != PoolSelectionRandom || len(effective.AgentPool.Models) != 1 || effective.AgentPool.Models[0] != unavailableLite {
		t.Fatalf("coordinator edit lost device roles: %+v", effective)
	}
	projectPool := AgentPool{Selection: PoolSelectionFirst, Models: []ModelRef{candidate}}
	testutil.FailErr(t, "assign project workers", service.ApplyModelPolicy(t.Context(), SettingsScopeProject, project, ModelPolicyPatch{AgentPool: &projectPool}))
	testutil.FailErr(t, "restore device workers", service.ApplyModelPolicy(t.Context(), SettingsScopeProject, project, ModelPolicyPatch{AgentPool: &AgentPool{Selection: PoolSelectionRoundRobin}}))
	restored := mustPolicy(t, store, SettingsScopeProject, project)
	if restored.Coordinator != candidate || restored.AgentPool.Selection != PoolSelectionRandom || len(restored.AgentPool.Models) != 1 || restored.AgentPool.Models[0] != unavailableLite {
		t.Fatalf("worker reset changed other roles or lost selection: %+v", restored)
	}
	testutil.FailErr(t, "seed unavailable project summarizer", store.Update(SettingsScopeProject, project, testutil.SetTo(ModelPolicy{Coordinator: candidate, Lite: unavailableLite})))
	// A full-form save can repeat an unchanged unavailable assignment.
	testutil.FailErr(t, "save unchanged unavailable summarizer", service.ApplyModelPolicy(t.Context(), SettingsScopeProject, project, ModelPolicyPatch{Lite: &unavailableLite, Coordinator: &candidate}))
	newlyUnavailable := ModelRef{ProviderID: ref.ProviderID, Model: "also-absent-from-feed"}
	if err := service.ApplyModelPolicy(t.Context(), SettingsScopeProject, project, ModelPolicyPatch{Lite: &newlyUnavailable}); !errors.As(err, &unavailable) || !strings.Contains(err.Error(), PolicySlotLite) {
		t.Fatalf("new unavailable assignment must still be rejected: %v", err)
	}

	saved, err := store.Overlay(SettingsScopeProject, project)
	testutil.FailErr(t, "read unchanged policy after rejected update", err)
	if saved.Lite != unavailableLite || saved.Coordinator != candidate {
		t.Fatalf("rejected update changed policy: %+v", saved)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err = service.ValidateModelRef(ctx, ref, PolicySlotCoordinator); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled validation = %v", err)
	}
}

func TestModelAssignmentRejectionsPreserveIdentityAndPrecedence(t *testing.T) {
	service := &Service{Refusals: providerretry.NewModelRefusalGate()}
	ref := ModelRef{ProviderID: "cloud", Model: "candidate"}
	check := func(err error, want ModelRef, code string) {
		t.Helper()
		var rejection *ModelAssignmentError
		if !errors.As(err, &rejection) || rejection.Role != PolicySlotLite || rejection.Ref != want || rejection.Code != code || rejection.Reason == "" {
			t.Fatalf("expected %s for %+v, got %v", code, want, err)
		}
	}
	for code, input := range map[string]ModelRef{
		"missing_provider":     {Model: ref.Model},
		"missing_model":        {ProviderID: ref.ProviderID},
		"settings_unavailable": ref,
	} {
		check(service.ValidateModelRef(t.Context(), input, PolicySlotLite), input, code)
	}
	testutil.FailErr(t, "inherit without registry", service.ValidateModelRef(t.Context(), ModelRef{}, PolicySlotLite))
	service.Refusals.Note(ref.ProviderID, ref.Model, &providerretry.ModelRefusedError{Evidence: providerretry.RefusalEvidenceModelIdentity, Detail: "private"})
	outage := mergeResult{DiscoveryError: errors.New("private")}
	check(service.unassignableModelError("openai", ref, PolicySlotLite, outage), ref, "provider_refused")
	service.Refusals.Reset()
	var unavailable *ModelCatalogUnavailableError
	if err := service.unassignableModelError("openai", ref, PolicySlotLite, outage); !errors.As(err, &unavailable) || unavailable.Role != PolicySlotLite {
		t.Fatalf("reset did not restore discovery failure: %v", err)
	}
}

func TestModelAssignmentDiscoveryFailurePreservesRefusal(t *testing.T) {
	service := &Service{}
	ref := ModelRef{ProviderID: "cloud", Model: "candidate"}
	resolved := mergeResult{
		DiscoveryError: errors.New("fixture discovery failure"),
		Refused:        []modelinfo.Entry{{ID: ref.Model}},
	}
	err := service.unassignableModelError("openai", ref, PolicySlotLite, resolved)
	var unavailable *ModelCatalogUnavailableError
	if err == nil || errors.As(err, &unavailable) {
		t.Fatalf("explicit refusal = %v, want assignment rejection", err)
	}
}

func TestRegistryCatalogAuthoritativeReadyToAssign(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)

	catalogPath := filepath.Join(t.TempDir(), "providers.yaml")
	testutil.FailErr(t, "write catalog", os.WriteFile(catalogPath, []byte(`
providers:
  - id: openai
    kind: openai
    label: OpenAI
    base_url: https://api.openai.com/v1
    api_key_env: OPENAI_API_KEY
    models: []
    http_retry:
      max_retries: 1
      max_wait_ms: 1000
      backoff_ms: [1]
      statuses: [429]
      wait_headers: [Retry-After]
`), 0o600))

	localPath := filepath.Join(cfgDir, "providers.local.yaml")
	shipYAML, err := os.ReadFile(catalogPath)
	testutil.FailErr(t, "read ship", err)
	writeProvidersLocal(t, localPath, shipYAML)
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "catalog", err)
	slot, err := providercredentials.DefaultSlot()
	testutil.FailErr(t, "resolve credential slot", err)
	creds, err := providercredentials.Open(slot)
	testutil.FailErr(t, "creds", err)
	testutil.FailErr(t, "set key", creds.Set("openai", "sk-test"))

	reg, err := fixtureRegistry(t, cat, creds, nil)

	if err == nil {

		reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))

	}
	testutil.FailErr(t, "registry", err)

	thisFile := testpath.CallerFile()
	raw, err := os.ReadFile(filepath.Join(filepath.Dir(thisFile), "..", "modelfeed", "testdata", "models_dev_fixture.json"))
	testutil.FailErr(t, "fixture", err)

	feed, err := modelfeed.New(modelfeed.Options{
		CacheDir: filepath.Join(cfgDir, "modelfeed"),
		GetBytes: func(context.Context, string) ([]byte, error) { return raw, nil },
	})
	testutil.FailErr(t, "feed", err)
	_, err = feed.Refresh(context.Background())
	testutil.FailErr(t, "refresh", err)
	reg.SetModelFeed(t.Context(), feed)

	// Empty discovery (no live /models) must keep eligible catalog.
	models := reg.EffectiveModels(t.Context(), "openai")
	if len(models) == 0 {
		t.Fatal("expected eligible catalog models with empty discovery")
	}
	for _, m := range models {
		if m.ID == "text-embedding-3-small" || m.ID == "gpt-image-1" {
			t.Fatalf("non-eligible id %q in assignable list", m.ID)
		}
	}

	meta := providerMetaByID(t, reg.List(t.Context()), "openai")
	if !meta.ReadyToAssign {
		t.Fatal("expected ready_to_assign")
	}
	if !meta.CatalogAuthoritative {
		t.Fatal("expected catalog_authoritative")
	}
	if meta.CatalogStatus != modelfeed.StatusOK {
		t.Fatalf("catalog_status = %q", meta.CatalogStatus)
	}
}
