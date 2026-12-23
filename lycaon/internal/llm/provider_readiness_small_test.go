package llm

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	ollamaprovider "github.com/lycaon/lycaon/internal/llm/providers/ollama"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// MinimalShipHTTPRetryYAML is an indented http_retry block for synthetic ship
// fixtures. Production providers.yaml must declare full per-kind policy.
const MinimalShipHTTPRetryYAML = `    http_retry:
      max_retries: 1
      max_wait_ms: 1000
      backoff_ms: [1]
      statuses: [429]
      wait_headers: [Retry-After]
`

func TestPlatformsSupported(t *testing.T) {
	if !PlatformsSupported(nil, string(hostos.CatalogLinux)) {
		t.Fatal("empty platforms should allow all hosts")
	}
	if !PlatformsSupported([]string{string(hostos.CatalogMacOS)}, string(hostos.CatalogMacOS)) {
		t.Fatal("macos should match")
	}
	if PlatformsSupported([]string{string(hostos.CatalogMacOS)}, string(hostos.CatalogLinux)) {
		t.Fatal("macos-only should reject linux")
	}
}

func TestHostProductPlatformOverride(t *testing.T) {
	t.Setenv("LYCAON_TEST", "1")
	t.Cleanup(SetHostProductPlatformForTest(string(hostos.CatalogWindows)))
	if HostProductPlatform() != string(hostos.CatalogWindows) {
		t.Fatalf("HostProductPlatform = %q", HostProductPlatform())
	}
	if !PlatformsSupportedHere([]string{string(hostos.CatalogWindows)}) {
		t.Fatal("expected windows supported here")
	}
}

func TestBedrockReadinessRequiresRegionAndUsableAuthentication(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("AWS_CONFIG_FILE", configDir+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", configDir+"/credentials")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_REGION", "us-west-2")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret-key")

	if configuration, authentication := providerauth.BedrockReadiness(context.Background(), "", ""); configuration != "valid" || authentication != "unverified" {
		t.Fatalf("ambient readiness = %s/%s, want valid/unverified", configuration, authentication)
	}
	if configuration, authentication := providerauth.BedrockReadiness(context.Background(), "us-east-1", "bedrock-api-key"); configuration != "valid" || authentication != "unverified" {
		t.Fatalf("stored-key readiness = %s/%s, want valid/unverified", configuration, authentication)
	}

	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	if configuration, authentication := providerauth.BedrockReadiness(context.Background(), "", "bedrock-api-key"); configuration != "invalid" || authentication != "missing" {
		t.Fatalf("region-less readiness = %s/%s, want invalid/missing", configuration, authentication)
	}
}

// Factory-built profiles select the completion-cap field for each provider kind.
func TestCompletionCapFieldByProviderKind(t *testing.T) {
	cases := []struct {
		kind      string
		wantField string
		deadField string
	}{
		{kind: "openai", wantField: "max_completion_tokens", deadField: "max_tokens"},
		{kind: "openai-compatible", wantField: "max_tokens", deadField: "max_completion_tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			built, err := driverFactories.Build(context.Background(), tc.kind, providerBuild{
				entry: CatalogEntry{
					ID:      tc.kind,
					Kind:    tc.kind,
					BaseURL: "http://localhost/v1",
					Models:  []modelinfo.Entry{{ID: "m", MaxTokens: 8192}},
				},
				apiKey: "k",
			})
			testutil.FailErr(t, "build provider", err)
			provider, ok := built.(*openaicompat.Provider)
			if !ok {
				t.Fatalf("kind %q built %T, want *OpenAIProvider", tc.kind, built)
			}

			body, err := provider.Prepare(modelcall.CompletionRequest{Model: "m"}, false)
			testutil.FailErr(t, "encode request", err)
			var wire map[string]any
			testutil.FailErr(t, "decode request", json.Unmarshal(body, &wire))

			if wire[tc.wantField] != float64(8192) {
				t.Fatalf("%s = %v, want 8192; body=%s", tc.wantField, wire[tc.wantField], body)
			}
			if _, exists := wire[tc.deadField]; exists {
				t.Fatalf("kind %q emitted %s: %s", tc.kind, tc.deadField, body)
			}
		})
	}
}

func TestHydrateProviderModelsDoesNotMutatePublishedProvider(t *testing.T) {
	original := openaicompat.New("openai", "https://example.invalid/v1", "key", []modelinfo.Entry{{ID: "old"}})
	hydrated := hydrateProviderModels(original, []modelinfo.Entry{{ID: "new"}})

	if got := original.Models(); len(got) != 1 || got[0].ID != "old" {
		t.Fatalf("published provider mutated in place: %+v", got)
	}
	if hydrated == original {
		t.Fatal("hydration returned the published provider object")
	}
	if got := hydrated.Models(); len(got) != 1 || got[0].ID != "new" {
		t.Fatalf("hydrated provider models = %+v", got)
	}
}

func TestHydrateProviderModelsCanPublishAnEmptyCatalog(t *testing.T) {
	original := openaicompat.New("openai", "https://example.invalid/v1", "key", []modelinfo.Entry{{ID: "stale"}})
	hydrated := hydrateProviderModels(original, nil)
	if got := hydrated.Models(); len(got) != 0 {
		t.Fatalf("empty refresh retained stale models: %+v", got)
	}
	if got := original.Models(); len(got) != 1 || got[0].ID != "stale" {
		t.Fatalf("empty refresh mutated published provider: %+v", got)
	}
}

func TestHydrateProviderModelsInstallsNativeDiscoveryCapabilities(t *testing.T) {
	original := ollamaprovider.New("ollama", "http://localhost:11434/v1", "", []modelinfo.Entry{{ID: "vision-model"}})
	hydrated, ok := hydrateProviderModels(original, []modelinfo.Entry{{
		ID:           "vision-model",
		Capabilities: modelinfo.ModelCapabilities{Vision: modelinfo.Evidence(modelinfo.CapabilitySupported, "ollama-show")},
	}}).(*ollamaprovider.Provider)
	if !ok {
		t.Fatalf("hydrated provider type = %T", hydrated)
	}
	entry, ok := hydrated.ModelEntry("vision-model")
	if !ok || !modelinfo.Supported(entry.EffectiveCapabilities().Vision) {
		t.Fatalf("hydrated entry = %+v, %v", entry, ok)
	}
	originalEntry, _ := original.ModelEntry("vision-model")
	if modelinfo.Supported(originalEntry.EffectiveCapabilities().Vision) {
		t.Fatal("native hydration mutated the published provider")
	}
}

func TestRegistryTestConnectivityAzureProbesDataPlaneKey(t *testing.T) {
	const validKey = "valid-azure-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/openai/v1/models" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("api-key") != validKey {
			http.Error(w, "invalid key", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []any{}})
	}))
	t.Cleanup(srv.Close)

	newRegistry := func(t *testing.T, key string) *Registry {
		t.Helper()
		entry := CatalogEntry{
			ID:             "azure",
			Kind:           "azure",
			BaseURL:        srv.URL,
			APIKeyEnv:      "TEST_AZURE_KEY",
			RequiresAPIKey: true,
			Models:         []modelinfo.Entry{{ID: "customer-deployment", PricedAs: "gpt-4o"}},
		}
		catalog := mustTestProviderCatalog(t, entry)
		credentials := credentialstest.Open(t, t.TempDir()+"/credential-vault.age")
		testutil.FailErr(t, "store Azure key", credentials.Set("azure", key))
		registry, err := fixtureRegistry(t, catalog, credentials, nil)
		if err == nil {
			registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
		}
		testutil.FailErr(t, "create registry", err)
		registry.discoveryClient = srv.Client()
		return registry
	}

	count, err := newRegistry(t, validKey).TestConnectivity(t.Context(), "azure")
	testutil.FailErr(t, "test valid Azure connection", err)
	if count != 1 {
		t.Fatalf("models = %d, want the configured deployment", count)
	}
	if _, err := newRegistry(t, "bogus").TestConnectivity(t.Context(), "azure"); err == nil {
		t.Fatal("bogus Azure key passed TestConnectivity")
	}
}

func TestValidRegionIdentifier(t *testing.T) {
	for _, region := range []string{"us-east-1", "europe-west1"} {
		if !providerauth.ValidRegionIdentifier(region) {
			t.Errorf("valid region %q rejected", region)
		}
	}
	for _, region := range []string{"", "US-EAST-1", "-west", "west-", "west/east"} {
		if providerauth.ValidRegionIdentifier(region) {
			t.Errorf("invalid region %q accepted", region)
		}
	}
}

func TestNewProviderForEntryAttachesHTTPRetry(t *testing.T) {
	policy := providerretry.ProviderHTTPRetry{
		MaxRetries:  7,
		MaxWaitMs:   1000,
		BackoffMs:   []int{1, 1, 1, 1, 1, 1, 1},
		Statuses:    []int{429},
		WaitHeaders: []string{"Retry-After"},
	}
	for _, kind := range []string{"openai", "anthropic", "ollama", "fireworks"} {
		t.Run(kind, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Model discovery and context probes share the server; count completion attempts only.
				path := r.URL.Path
				if strings.HasSuffix(path, "/chat/completions") || strings.HasSuffix(path, "/messages") || strings.HasSuffix(path, "/api/chat") {
					calls.Add(1)
				}
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":{"message":"rate limit exceeded"}}`))
			}))
			defer server.Close()
			entry := CatalogEntry{ID: "p", Kind: kind, BaseURL: server.URL + "/v1", HTTPRetry: policy, Models: []modelinfo.Entry{{ID: "model", ContextLength: 32768, ThinkStyle: "none"}}}
			reg, err := fixtureRegistry(t, mustTestProviderCatalog(t, entry), credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
			if err == nil {
				reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
			}
			if err != nil {
				t.Fatalf("NewRegistry: %v", err)
			}
			p, err := newProviderForEntry(context.Background(), entry, "key", reg.providerRetryPolicy(entry), reg.cloudflareUsage, reg.discoveryClient, nil)
			if err != nil {
				t.Fatalf("newProviderForEntry: %v", err)
			}
			_, err = p.Complete(t.Context(), modelcall.CompletionRequest{Model: "model", Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}}})
			limited, ok := failure.AsProviderRateLimited(err)
			if !ok || limited.Attempts != 8 || calls.Load() != 8 {
				t.Fatalf("factory retry policy: requests=%d error=%v, want eight rate-limited attempts", calls.Load(), err)
			}
		})
	}

}

func declaredKinds(t *testing.T) *providerkind.Catalog {
	t.Helper()
	kinds, err := providerkind.Load()
	testutil.FailErr(t, "load provider kinds", err)
	return kinds
}

// The adapter registry and the kind catalog name the same set, so no declared
// kind lacks an adapter and no adapter serves an undeclared kind.
func TestAdapterRegistryMatchesDeclaredKinds(t *testing.T) {
	adapters := slices.Sorted(maps.Keys(driverConstructors))
	if declared := declaredKinds(t).Names(); !slices.Equal(adapters, declared) {
		t.Fatalf("adapter kinds = %v, declared kinds = %v", adapters, declared)
	}
}

func TestUndeclaredKindHasNoAdapter(t *testing.T) {
	_, err := driverFactories.Build(t.Context(), "undeclared-kind", providerBuild{entry: CatalogEntry{ID: "x", Kind: "undeclared-kind"}})
	if err == nil {
		t.Fatal("an undeclared kind built an adapter")
	}
}

func TestKindTemplatesCarryTheDeclaredFacts(t *testing.T) {
	catalog, err := NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "NewProviderCatalogAt", err)
	templates := catalog.KindTemplates()
	if len(templates) == 0 {
		t.Fatal("no kind templates")
	}
	for _, tmpl := range templates {
		spec, ok := providerkind.Lookup(tmpl.Kind)
		if !ok {
			t.Errorf("template kind %q is not declared", tmpl.Kind)
			continue
		}
		if tmpl.PickerGroup != spec.PickerGroup || tmpl.RequiresDeployments != spec.RequiresDeployments() ||
			tmpl.RequiresAccountID != spec.RequiresAccountID || tmpl.APIKeyOptional != spec.APIKeyOptional {
			t.Errorf("%s template = %+v, declared %+v", tmpl.Kind, tmpl, spec)
		}
	}
}

// Adaptive orchestration effort validates exactly where the kind declares it.
func TestAdaptiveEffortFollowsTheDeclaredKind(t *testing.T) {
	for _, name := range declaredKinds(t).Names() {
		spec, _ := providerkind.Lookup(name)
		for _, effort := range []string{"low", "medium", "high"} {
			err := ProviderEntry{ID: name, Kind: name, AdaptiveOrchestrationEffort: effort}.validateThinkingControls()
			if (err == nil) != spec.AdaptiveOrchestrationEffort {
				t.Errorf("%s effort %q: err = %v, declared %v", name, effort, err, spec.AdaptiveOrchestrationEffort)
			}
		}
	}
}

// Endpoint validation accepts a resource root for every declared network kind,
// refuses a path exactly where the kind derives its chat base from the root,
// and refuses a kind the catalog does not declare.
func TestEndpointValidationFollowsTheDeclaredChatBase(t *testing.T) {
	for _, name := range declaredKinds(t).Names() {
		spec, _ := providerkind.Lookup(name)
		if spec.BundledRuntime() {
			if ValidateProviderProtocolBase(name, "https://host.example") == nil {
				t.Errorf("%s: the bundled runtime accepted a network endpoint", name)
			}
			continue
		}
		if err := ValidateProviderProtocolBase(name, "https://host.example"); err != nil {
			t.Errorf("%s: resource root refused: %v", name, err)
		}
		withPath := ValidateProviderProtocolBase(name, "https://host.example/v1") != nil
		if withPath != (spec.ChatBaseURL == providerkind.ChatBaseURLResourceRootOpenAIV1) {
			t.Errorf("%s: endpoint with a path refused = %v, chat_base_url %q", name, withPath, spec.ChatBaseURL)
		}
		entry := CatalogEntry{ID: name, Kind: name, BaseURL: "https://host.example"}
		if got := chatBaseURL(entry); got != spec.ChatBase(entry.BaseURL) {
			t.Errorf("%s: chat base %q, declared %q", name, got, spec.ChatBase(entry.BaseURL))
		}
	}
	if ValidateProviderProtocolBase("undeclared-kind", "https://host.example") == nil {
		t.Error("an undeclared kind validated")
	}
}

func TestReloadRefusesUndeclaredKinds(t *testing.T) {
	t.Run("ship template", func(t *testing.T) {
		stageShipProviders(t, `providers:
  - id: undeclared-kind
    kind: undeclared-kind
    base_url: https://host.example
    api_key_env: ""
    models: []
    http_retry:
      max_retries: 0
      max_wait_ms: 1000
      backoff_ms: []
      statuses: [429]
      wait_headers: [Retry-After]
`)
		_, err := NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
		var undeclared *UndeclaredKindError
		if !errors.As(err, &undeclared) || undeclared.Kind != "undeclared-kind" {
			t.Fatalf("err = %v, want UndeclaredKindError for undeclared-kind", err)
		}
	})
	t.Run("stored instance", func(t *testing.T) {
		local := filepath.Join(t.TempDir(), "providers.local.yaml")
		testutil.FailErr(t, "write local providers", os.WriteFile(local, []byte(`providers:
  - id: mine
    kind: undeclared-kind
    base_url: https://host.example
`), 0o600))
		_, err := NewProviderCatalogAt(local)
		var undeclared *UndeclaredKindError
		if !errors.As(err, &undeclared) || undeclared.Kind != "undeclared-kind" {
			t.Fatalf("err = %v, want UndeclaredKindError for undeclared-kind", err)
		}
	})
}
