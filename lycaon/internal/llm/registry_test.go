package llm

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// mustCatalogCloneShipToLocal stages shipYAML as the ship catalog and clones it
// into local, the shape tests need when they want live instances rather than
// Add-picker templates.
func mustCatalogCloneShipToLocal(t *testing.T, shipYAML string) *ProviderCatalog {
	t.Helper()
	stageShipProviders(t, shipYAML)
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	if err := os.WriteFile(localPath, []byte(shipYAML), 0o644); err != nil {
		testutil.FailErr(t, "write providers.local", err)
	}
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "NewProviderCatalogAt failed", err)
	return catalog
}

func TestRegistryKeyResolutionStoredOnly(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: test-provider
    kind: openai-compatible
    base_url: https://example.com/v1
    api_key_env: TEST_LYCAON_API_KEY
    models:
      - id: model-a
` + MinimalShipHTTPRetryYAML

	credPath := filepath.Join(tmp, "credential-vault.age")
	creds := credentialstest.Open(t, credPath)

	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)

	t.Setenv("TEST_LYCAON_API_KEY", "env-key")
	if err := registry.Reload(t.Context()); err != nil {
		testutil.FailErr(t, "registry.Reload failed", err)
	}
	if registry.IsConfigured("test-provider") {
		t.Fatal("expected unconfigured: env alone must not configure")
	}
	entry, ok := catalog.Get("test-provider")
	if !ok {
		t.Fatal("catalog.Get(\"test-provider\") missing after reload")
	}
	if got := registry.resolveAPIKey(entry); got != "" {
		t.Fatalf("resolveAPIKey = %q, want empty (env ignored)", got)
	}

	if err := creds.Set("test-provider", "stored-key"); err != nil {
		testutil.FailErr(t, "creds.Set failed", err)
	}
	if err := registry.Reload(t.Context()); err != nil {
		testutil.FailErr(t, "registry.Reload failed", err)
	}
	if !registry.IsConfigured("test-provider") {
		t.Fatal("expected configured with stored credential")
	}
	if got := registry.resolveAPIKey(entry); got != "stored-key" {
		t.Fatalf("resolveAPIKey = %q, want stored-key", got)
	}
}

// A collection renders teacher requests through the student's configured
// serving provider; both local serving kinds must give the student the same
// conversation, and a hosted kind keeps its own layout.
func TestRegistryRendersRequestsThroughTheConfiguredServingProvider(t *testing.T) {
	entry := func(id, kind, extra, model string) string {
		return "  - id: " + id + "\n    kind: " + kind + "\n" + extra + "    base_url: http://127.0.0.1:9/v1\n    api_key_env: \"\"\n    models:\n      - " + model + "\n" + MinimalShipHTTPRetryYAML
	}
	shipYAML := "providers:\n" +
		entry("student-ollama", "ollama", "", "{id: student-e4b, context_length: 32768}") +
		entry("student-local", "openai-compatible", "    reasoning_wire: reasoning_content\n", "{id: student-e4b, context_length: 32768}") +
		entry("student-tiny", "ollama", "", "{id: student-e4b, context_length: 64}") +
		entry("hosted", "fireworks", "", "{id: teacher}")
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)
	req := modelcall.CompletionRequest{Messages: []api.Message{
		{Role: api.MessageRoleSystem, Content: "host guidance"},
		{Role: api.MessageRoleUser, Content: "read a.go"},
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "a.go"}}}},
		{Role: api.MessageRoleTool, Content: "package a", ToolResult: &api.ToolResult{Content: "package a", Tool: "read", ToolCallID: "c1"}},
		{Role: api.MessageRoleSystem, Content: "host note after the tool"},
	}}
	type turn struct{ Role, Content string }
	render := func(provider string) (string, []turn) {
		t.Helper()
		kind, body, err := registry.RenderRequest(t.Context(), provider, "student-e4b", req)
		testutil.FailErr(t, "render "+provider, err)
		var wire struct {
			Model    string `json:"model"`
			Messages []turn `json:"messages"`
		}
		testutil.FailErr(t, "decode "+provider, json.Unmarshal(body, &wire))
		if wire.Model != "student-e4b" {
			t.Fatalf("%s model = %q", provider, wire.Model)
		}
		return kind, wire.Messages
	}
	systems := func(turns []turn) int {
		n := 0
		for _, m := range turns {
			if m.Role == "system" {
				n++
			}
		}
		return n
	}
	ollamaKind, ollama := render("student-ollama")
	_, local := render("student-local")
	if ollamaKind != "ollama" || systems(ollama) != 1 || systems(local) != 1 {
		t.Fatalf("local serving keeps one leading system slot: ollama=%v local=%v", ollama, local)
	}
	if !slices.Equal(ollama, local) {
		t.Fatalf("local serving kinds disagree on the conversation:\nollama=%v\nlocal=%v", ollama, local)
	}
	if _, hosted := render("hosted"); systems(hosted) != 2 {
		t.Fatalf("hosted layout keeps the later host note: %v", hosted)
	}
	if _, _, err := registry.RenderRequest(t.Context(), "student-tiny", "student-e4b", req); err == nil {
		t.Fatal("a request over the declared window must not render")
	}
	if _, _, err := registry.RenderRequest(t.Context(), "absent", "m", req); err == nil {
		t.Fatal("an unconfigured provider must not render")
	}
}

func TestRegistryOllamaConfiguredWithoutKey(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: ollama
    base_url: http://localhost:11434/v1
    api_key_env: ""
    models:
      - id: llama3.1
` + MinimalShipHTTPRetryYAML

	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)
	if !registry.IsConfigured("ollama") {
		t.Fatal("ollama should be configured without api key")
	}
}

func TestRegistryProviderMutationInvalidatesAuthenticationObservationAtomically(t *testing.T) {
	shipYAML := `providers:
  - id: local
    kind: ollama
    base_url: http://localhost:11434/v1
    api_key_env: ""
    models: []
` + MinimalShipHTTPRetryYAML
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry", err)
	registry.publishConnectivityResult(registry.snapshot.Load(), "local", nil)
	if _, ok := registry.snapshot.Load().observations["local"]; !ok {
		t.Fatal("authentication observation was not published")
	}
	testutil.FailErr(t, "reload provider mutation", registry.ReloadProviderMutation(t.Context(), "local"))
	if _, ok := registry.snapshot.Load().observations["local"]; ok {
		t.Fatal("provider mutation retained a stale authentication observation")
	}
}

func TestRegistryAnyConfigured(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: test-provider
    kind: openai-compatible
    base_url: https://example.com/v1
    api_key_env: TEST_LYCAON_ANY_KEY
    models:
      - id: model-a
` + MinimalShipHTTPRetryYAML
	creds := credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age"))
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)
	t.Setenv("TEST_LYCAON_ANY_KEY", "secret")
	if registry.IsConfigured("test-provider") {
		t.Fatal("environment key configured the hosted provider")
	}
	before := registry.ConfiguredCount()
	if registry.AnyConfigured() != (before > 0) {
		t.Fatal("configured status disagrees with provider count")
	}
	if err := creds.Set("test-provider", "secret"); err != nil {
		testutil.FailErr(t, "creds.Set failed", err)
	}
	if err := registry.Reload(t.Context()); err != nil {
		testutil.FailErr(t, "registry.Reload failed", err)
	}
	if !registry.AnyConfigured() {
		t.Fatal("expected configured provider after storing API key")
	}
	if got := registry.ConfiguredCount(); got != before+1 || !registry.IsConfigured("test-provider") {
		t.Fatalf("ConfiguredCount = %d, want %d with hosted provider configured", got, before+1)
	}
}

func TestRegistryKeepsMultipleProvidersForIndependentModelAssignments(t *testing.T) {
	tmp := t.TempDir()
	bundled := filepath.Join(tmp, "providers.yaml")
	data := `providers:
  - id: provider-a
    kind: openai-compatible
    base_url: https://a.example.com/v1
    api_key_env: PROVIDER_A_KEY
    models:
      - id: model-a
` + MinimalShipHTTPRetryYAML + `  - id: provider-b
    kind: openai-compatible
    base_url: https://b.example.com/v1
    api_key_env: PROVIDER_B_KEY
    models:
      - id: model-b
` + MinimalShipHTTPRetryYAML
	if err := os.WriteFile(bundled, []byte(data), 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	catalog := mustCatalogCloneShipToLocal(t, data)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry", err)
	if got := registry.snapshot.Load().ids; !slices.Contains(got, "provider-a") || !slices.Contains(got, "provider-b") {
		t.Fatalf("registered providers = %v, want both independent instances", got)
	}
	for _, ref := range []ModelRef{
		{ProviderID: "provider-a", Model: "model-a"},
		{ProviderID: "provider-b", Model: "model-b"},
	} {
		if _, err := registry.Get(ref.ProviderID); err != nil {
			t.Fatalf("model assignment %+v cannot resolve its provider: %v", ref, err)
		}
	}
}

func TestRegistryListNeverIncludesSecrets(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: test-provider
    kind: openai-compatible
    base_url: https://example.com/v1
    api_key_env: TEST_LYCAON_LIST_KEY
    models:
      - id: model-a
` + MinimalShipHTTPRetryYAML

	creds := credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age"))
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)

	if err := creds.Set("test-provider", "super-secret-key"); err != nil {
		testutil.FailErr(t, "creds.Set failed", err)
	}
	if err := registry.Reload(t.Context()); err != nil {
		testutil.FailErr(t, "registry.Reload failed", err)
	}

	providers := registry.List(t.Context())
	if meta := providerMetaByID(t, providers, "test-provider"); meta.BaseURL == "" {
		t.Fatalf("meta missing base_url: %+v", meta)
	}
	encoded, err := json.Marshal(providers)
	testutil.FailErr(t, "encode provider metadata", err)
	if strings.Contains(string(encoded), "super-secret-key") {
		t.Fatal("provider metadata exposed the stored credential")
	}
}

func TestRegistryListCacheIgnoresStaleRefreshAfterInvalidate(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: test-provider
    kind: openai-compatible
    base_url: https://example.com/v1
    api_key_env: TEST_LYCAON_CACHE_KEY
    models:
      - id: model-a
` + MinimalShipHTTPRetryYAML
	creds := credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age"))
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)

	warm := registry.ListCached(t.Context())
	var unconfigured bool
	for _, p := range warm {
		if p.ID == "test-provider" && !p.Configured {
			unconfigured = true
		}
	}
	if !unconfigured {
		t.Fatal("expected test-provider unconfigured before credential")
	}

	_, _, _, staleGen := registry.listCache.Read()
	registry.listCache.Expire()

	_ = registry.ListCached(t.Context()) // schedules background refresh with staleGen

	if err := creds.Set("test-provider", "stored-key"); err != nil {
		testutil.FailErr(t, "creds.Set failed", err)
	}
	if err := registry.Reload(t.Context()); err != nil {
		testutil.FailErr(t, "registry.Reload failed", err)
	}
	fresh := registry.ListCached(t.Context())
	var configured bool
	for _, p := range fresh {
		if p.ID == "test-provider" && p.Configured && p.CredentialPresent {
			configured = true
		}
	}
	if !configured {
		t.Fatal("expected configured after credential + ListCached")
	}

	// Simulate a late stale refresh completing after invalidate/reload.
	registry.listCache.Store(warm, staleGen)

	again := registry.ListCached(t.Context())
	for _, p := range again {
		if p.ID == "test-provider" && !p.Configured {
			t.Fatal("stale list refresh must not overwrite post-credential cache")
		}
	}
}

// A credential rebuild invalidates an in-flight list read.
func TestRegistryListCacheReadDuringCredentialRebuildDoesNotPinStaleList(t *testing.T) {
	discoveryStarted := make(chan struct{})
	releaseDiscovery := make(chan struct{})
	var startedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseDiscovery) }) }
	t.Cleanup(release)
	// Only the rebuild's discovery carries the stored key; it blocks until released.
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			startedOnce.Do(func() { close(discoveryStarted) })
			<-releaseDiscovery
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"model-a","object":"model"}]}`))
	}))
	t.Cleanup(backend.Close)

	shipYAML := `providers:
  - id: test-provider
    kind: openai-compatible
    base_url: ` + backend.URL + `
    api_key_env: TEST_LYCAON_REBUILD_KEY
    models:
      - id: model-a
` + MinimalShipHTTPRetryYAML
	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)

	find := func(list []api.ProviderMeta) *api.ProviderMeta {
		for i := range list {
			if list[i].ID == "test-provider" {
				return &list[i]
			}
		}
		return nil
	}
	if before := find(registry.ListCached(t.Context())); before == nil || before.CredentialPresent {
		t.Fatalf("expected test-provider listed without a credential, got %+v", before)
	}

	testutil.FailErr(t, "creds.Set failed", creds.Set("test-provider", "stored-key"))
	reloadDone := make(chan error, 1)
	go func() { reloadDone <- registry.ReloadProviderMutation(t.Context(), "test-provider") }()
	select {
	case <-discoveryStarted:
	case <-t.Context().Done():
		t.Fatal("credential rebuild never reached discovery")
	}
	_ = registry.ListCached(t.Context())
	release()
	testutil.FailErr(t, "reload provider mutation", <-reloadDone)

	after := find(registry.ListCached(t.Context()))
	if after == nil || !after.CredentialPresent || !after.Configured {
		t.Fatalf("list read during the rebuild pinned a stale entry: %+v", after)
	}
}

func TestProviderCatalogRemoveHardDeletes(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: fireworks
    base_url: https://api.fireworks.ai/inference/v1
    api_key_env: FIREWORKS_API_KEY
    models:
      - id: model-a
    http_retry:
      max_retries: 1
      max_wait_ms: 1000
      backoff_ms: [1]
      statuses: [429]
      wait_headers: [Retry-After]
`
	localPath := filepath.Join(tmp, "providers.local.yaml")
	stageShipProviders(t, shipYAML)
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "NewProviderCatalogAt failed", err)
	if _, ok := catalog.Get("fireworks"); ok {
		t.Fatal("first-run local must stay empty — ship kinds are Add templates only")
	}
	if err := catalog.Put(ProviderEntry{
		ID:      "fireworks",
		Kind:    "fireworks",
		BaseURL: "https://api.fireworks.ai/inference/v1",
		Models:  []modelinfo.Entry{{ID: "model-a"}},
	}); err != nil {
		testutil.FailErr(t, "catalog.Put failed", err)
	}
	if err := catalog.Reload(); err != nil {
		testutil.FailErr(t, "catalog.Reload failed", err)
	}
	entry, ok := catalog.Get("fireworks")
	if !ok || entry.BaseURL != "https://api.fireworks.ai/inference/v1" {
		t.Fatalf("put fireworks = %#v ok=%v", entry, ok)
	}
	if err := catalog.Put(ProviderEntry{
		ID:      "fireworks",
		Kind:    "fireworks",
		BaseURL: "http://127.0.0.1:60242",
		Models:  []modelinfo.Entry{{ID: "model-a"}},
	}); err != nil {
		testutil.FailErr(t, "catalog.Put failed", err)
	}
	if err := catalog.Reload(); err != nil {
		testutil.FailErr(t, "catalog.Reload failed", err)
	}
	entry, _ = catalog.Get("fireworks")
	if entry.BaseURL != "http://127.0.0.1:60242" {
		t.Fatalf("updated base_url = %q", entry.BaseURL)
	}
	removed, err := catalog.Remove("fireworks")
	if err != nil || !removed {
		t.Fatalf("Remove fireworks: removed=%v err=%v", removed, err)
	}
	if err := catalog.Reload(); err != nil {
		testutil.FailErr(t, "catalog.Reload failed", err)
	}
	if _, ok := catalog.Get("fireworks"); ok {
		t.Fatal("after remove fireworks must not reappear from ship catalog")
	}
	removed, err = catalog.Remove("fireworks")
	if err != nil || removed {
		t.Fatalf("second Remove: removed=%v err=%v", removed, err)
	}
	kinds := catalog.KindTemplates()
	if len(kinds) != 1 || kinds[0].Kind != "fireworks" {
		t.Fatalf("KindTemplates = %#v", kinds)
	}
}

func TestProviderCatalogFirstRunLocalEmpty(t *testing.T) {
	tmp := t.TempDir()
	shipYAML := `providers:
  - id: openai
    base_url: https://api.openai.com/v1
    api_key_env: OPENAI_API_KEY
    models: []
` + MinimalShipHTTPRetryYAML
	local := filepath.Join(tmp, "providers.local.yaml")
	stageShipProviders(t, shipYAML)
	catalog, err := NewProviderCatalogAt(local)
	testutil.FailErr(t, "NewProviderCatalogAt", err)
	if got := catalog.List(); len(got) != 1 || got[0].ID != IncludedProviderID {
		t.Fatalf("first-run List = %#v, want included provider", got)
	}
	data, err := os.ReadFile(local)
	testutil.FailErr(t, "read local", err)
	if !strings.Contains(string(data), "providers:") {
		t.Fatalf("local file missing providers key: %s", data)
	}
}

func TestProviderCatalogPutUsesReplacementHTTPRetry(t *testing.T) {
	shipYAML := `providers:
  - id: hosted
    kind: openai
    base_url: https://ship.example/v1
    api_key_env: HOSTED_KEY
    models: []
` + MinimalShipHTTPRetryYAML
	localYAML := `providers:
  - id: hosted-1
    kind: openai
    label: Before
    base_url: https://local.example/v1
    api_key_env: HOSTED_KEY
    models: []
    http_retry:
      max_retries: 2
      max_wait_ms: 2000
      backoff_ms: [10, 20]
      statuses: [429]
      wait_headers: [Retry-After]
`
	stageShipProviders(t, shipYAML)
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte(localYAML))
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "NewProviderCatalogAt", err)

	err = catalog.Put(ProviderEntry{
		ID: "hosted-1", Kind: "openai", Label: "After",
		BaseURL: "https://local.example/v1", APIKeyEnv: "HOSTED_KEY", Models: []modelinfo.Entry{},
	})
	testutil.FailErr(t, "ProviderCatalog.Put", err)
	testutil.FailErr(t, "ProviderCatalog.Reload", catalog.Reload())
	entry, ok := catalog.Get("hosted-1")
	if !ok {
		t.Fatal("updated provider missing")
	}
	if entry.Label != "After" || entry.HTTPRetry.MaxRetries != 1 || len(entry.HTTPRetry.BackoffMs) != 1 {
		t.Fatalf("updated provider = %+v, want ship retry policy on full replacement", entry)
	}
	stored, err := os.ReadFile(localPath)
	testutil.FailErr(t, "read replaced local provider", err)
	if strings.Contains(string(stored), "http_retry:") {
		t.Fatalf("inherited retry policy was snapshotted into local config: %s", stored)
	}
}

func TestProviderCatalogPutRejectsKindChange(t *testing.T) {
	shipYAML := `providers:
  - id: hosted
    kind: openai
    base_url: https://ship.example/v1
    api_key_env: HOSTED_KEY
    models: []
` + MinimalShipHTTPRetryYAML
	localYAML := `providers:
  - id: hosted-1
    kind: openai
    base_url: https://local.example/v1
    api_key_env: HOSTED_KEY
    models: []
` + MinimalShipHTTPRetryYAML
	stageShipProviders(t, shipYAML)
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte(localYAML))
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "NewProviderCatalogAt", err)

	err = catalog.Put(ProviderEntry{
		ID: "hosted-1", Kind: "openai-compatible", BaseURL: "https://other.example/v1",
		APIKeyEnv: "OTHER_KEY", Models: []modelinfo.Entry{},
	})
	if err == nil || !strings.Contains(err.Error(), "kind is immutable") {
		t.Fatalf("ProviderCatalog.Put kind change error = %v, want immutable rejection", err)
	}
	testutil.FailErr(t, "ProviderCatalog.Reload", catalog.Reload())
	entry, ok := catalog.Get("hosted-1")
	if !ok || entry.Kind != "openai" || entry.BaseURL != "https://local.example/v1" {
		t.Fatalf("provider after rejected kind change = %+v, found %v", entry, ok)
	}
}

func TestRegistryListIncludesCatalogWhenSnapshotNil(t *testing.T) {
	shipYAML := `providers:
  - id: fireworks-1
    kind: fireworks
    base_url: https://api.fireworks.ai/inference/v1
    api_key_env: FIREWORKS_API_KEY
    models:
      - id: glm
` + MinimalShipHTTPRetryYAML
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry", err)
	registry.snapshot.Store(nil)

	list := registry.List(t.Context())
	meta := providerMetaByID(t, list, "fireworks-1")
	if meta.Configured || meta.ReadyToAssign {
		t.Fatalf("missing snapshot must be not ready: %+v", meta)
	}
}

func TestRegistryListIncludesCatalogWhenSnapshotOmitsInstance(t *testing.T) {
	shipYAML := `providers:
  - id: fireworks-1
    kind: fireworks
    base_url: https://api.fireworks.ai/inference/v1
    api_key_env: FIREWORKS_API_KEY
    models:
      - id: glm
` + MinimalShipHTTPRetryYAML + `  - id: ollama-1
    kind: ollama
    base_url: http://localhost:11434/v1
    api_key_env: ""
    models:
      - id: gemma4
` + MinimalShipHTTPRetryYAML
	catalog := mustCatalogCloneShipToLocal(t, shipYAML)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry", err)
	current := registry.snapshot.Load()
	if current == nil {
		t.Fatal("expected snapshot after NewRegistry")
	}
	keep := current.providers["ollama-1"]
	if keep == nil {
		t.Fatal("expected ollama-1 in snapshot")
	}
	registry.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{
		Providers:        map[string]modelcall.Provider{"ollama-1": keep},
		Entries:          map[string]CatalogEntry{"ollama-1": current.entries["ollama-1"]},
		CredentialValues: map[string]string{"ollama-1": current.credentialValues["ollama-1"]},
		CredentialStored: map[string]bool{"ollama-1": current.credentialStored["ollama-1"]},
		Configured:       map[string]bool{"ollama-1": current.configured["ollama-1"]},
		Readiness:        map[string]providerReadiness{"ollama-1": current.readiness["ollama-1"]},
		DefaultID:        "ollama-1",
	}))

	list := registry.List(t.Context())
	found := map[string]bool{}
	for _, meta := range list {
		found[meta.ID] = true
		if meta.ID == "fireworks-1" && (meta.Configured || meta.ReadyToAssign) {
			t.Fatalf("omitted snapshot instance must be not ready: %+v", meta)
		}
	}
	if !found["fireworks-1"] || !found["ollama-1"] {
		t.Fatalf("List = %#v, want both catalog instances", list)
	}
}

// For every ship provider kind whose driver renders offline, RenderRequest
// returns the body the registry dispatches to that route, prompt-cache
// markers and keys included. A kind without an offline serializer refuses to
// render. The recorder answers 400, after which a driver may send its own
// fallback, so the first body each route receives is the one compared.
func TestRenderedRequestIsTheDispatchedBody(t *testing.T) {
	var mu sync.Mutex
	var sent [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var probe struct {
			Messages []json.RawMessage `json:"messages"`
		}
		if r.Method == http.MethodPost && json.Unmarshal(body, &probe) == nil && len(probe.Messages) > 0 {
			mu.Lock()
			sent = append(sent, body)
			mu.Unlock()
		}
		http.Error(w, `{"error":{"message":"recorded"}}`, http.StatusBadRequest)
	}))
	t.Cleanup(srv.Close)

	ship, err := LoadProviderConfig()
	testutil.FailErr(t, "load ship providers", err)
	const model = "anthropic/claude-test"
	var entries []CatalogEntry
	for _, p := range ship.Providers {
		// Vertex derives its endpoint from ambient Google credentials, never
		// from the catalog base URL, so it has no loopback route.
		if p.Kind == "vertex" {
			continue
		}
		base := srv.URL + "/" + p.Kind + "/v1"
		if p.Kind == "cloudflare-workers-ai" {
			base = srv.URL + "/accounts/parity/ai/v1" // The driver reads its account from the path.
		}
		entries = append(entries, CatalogEntry{
			ID: p.Kind, Kind: p.Kind, BaseURL: base, RequiresAPIKey: true,
			Models: []modelinfo.Entry{{ID: model, ContextLength: 200_000}},
		})
	}
	if len(entries) < 10 {
		t.Fatalf("ship catalog yields %d provider kinds", len(entries))
	}
	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	for _, e := range entries {
		testutil.FailErr(t, "store key", creds.Set(e.ID, "test-key"))
	}
	registry, err := fixtureRegistry(t, mustTestProviderCatalog(t, entries...), creds, nil)
	testutil.FailErr(t, "new registry", err)
	registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))

	req := modelcall.CompletionRequest{
		Model: model,
		Debug: modelcall.RequestDebug{SessionID: "render-parity-session"},
		Messages: []api.Message{
			{Role: api.MessageRoleSystem, Content: "host guidance"},
			{Role: api.MessageRoleUser, Content: "read a.go"},
			{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "read", Args: map[string]any{"path": "a.go"}}}},
			{Role: api.MessageRoleTool, Content: "package a", ToolResult: &api.ToolResult{Content: "package a", Tool: "read", ToolCallID: "c1"}},
			{Role: api.MessageRoleUser, Content: "summarize it"},
		},
	}
	rendered := 0
	for _, e := range entries {
		entry, _ := registry.Catalog().Get(e.ID)
		driver, err := newDriverForEntry(t.Context(), providerBuild{entry: entry})
		testutil.FailErr(t, "build "+e.Kind, err)
		_, body, renderErr := registry.RenderRequest(t.Context(), e.ID, model, req)
		if _, renders := driver.(modelcall.RequestRenderer); !renders {
			if renderErr == nil {
				t.Errorf("%s has no offline serializer yet rendered", e.Kind)
			}
			continue
		}
		testutil.FailErr(t, "render "+e.Kind, renderErr)
		mu.Lock()
		sent = nil
		mu.Unlock()
		if ch, err := registry.StreamWithSelection(t.Context(), &ModelSelection{ProviderID: e.ID, Model: model}, req); err == nil {
			for range ch {
			}
		}
		mu.Lock()
		dispatched := sent
		mu.Unlock()
		if len(dispatched) == 0 {
			t.Errorf("%s dispatched no request body", e.Kind)
			continue
		}
		if !bytes.Equal(body, dispatched[0]) {
			at := 0
			for at < len(body) && at < len(dispatched[0]) && body[at] == dispatched[0][at] {
				at++
			}
			from := max(at-40, 0)
			t.Errorf("%s rendered body differs from the dispatched body at byte %d:\nrendered:   %s\ndispatched: %s",
				e.Kind, at, body[from:min(at+120, len(body))], dispatched[0][from:min(at+120, len(dispatched[0]))])
		}
		rendered++
	}
	if rendered == 0 {
		t.Fatal("no ship provider kind renders offline")
	}
}
