package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerauth"
	"github.com/lycaon/lycaon/internal/llm/providerkind"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func TestDeviceConfigFilesUnchangedByOpen(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", configDir)
	configtest.Overlay(t, map[config.Rel]string{config.ModelPolicy: emptyModelPolicyYAML})

	localYAML := `providers:
  - id: keep-me
    kind: ollama
    base_url: http://localhost:11434/v1
    models:
      - id: gemma
`
	policyYAML := `coordinator:
  provider_id: fireworks-1
  model: glm
lite:
  provider_id: ollama-1
  model: gemma4
agent_pool:
  selection: first
  models:
    - provider_id: fireworks-1
      model: glm
`
	localPath := filepath.Join(configDir, "providers.local.yaml")
	policyPath := filepath.Join(configDir, "model-policy.yaml")
	testutil.FailErr(t, "write providers", os.WriteFile(localPath, []byte(localYAML), 0o600))
	testutil.FailErr(t, "write policy", os.WriteFile(policyPath, []byte(policyYAML), 0o600))
	beforeLocal, err := os.ReadFile(localPath)
	testutil.FailErr(t, "read providers", err)
	beforePolicy, err := os.ReadFile(policyPath)
	testutil.FailErr(t, "read policy", err)

	catalog, err := NewProviderCatalog()
	testutil.FailErr(t, "open catalog", err)
	_, err = NewPolicyStore()
	testutil.FailErr(t, "open policy", err)
	_, err = fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(configDir, "credential-vault.age")), nil)
	testutil.FailErr(t, "open registry", err)

	afterLocal, err := os.ReadFile(localPath)
	testutil.FailErr(t, "reread providers", err)
	if string(afterLocal) != string(beforeLocal) {
		t.Fatalf("opening catalog/registry rewrote providers.local.yaml")
	}
	afterPolicy, err := os.ReadFile(policyPath)
	testutil.FailErr(t, "reread policy", err)
	if string(afterPolicy) != string(beforePolicy) {
		t.Fatalf("opening policy store rewrote model-policy.yaml")
	}
}

func TestCloudflareReadinessRequiresAccountAndKey(t *testing.T) {
	for _, tc := range []struct {
		name          string
		account       string
		key           string
		configuration providerauth.ConfigurationState
		configured    bool
	}{
		{"placeholder with key", "YOUR_ACCOUNT_ID", "test-token", "invalid", false},
		{"lowercase placeholder", "your_account_id", "test-token", "invalid", false},
		{"empty account", "", "test-token", "invalid", false},
		{"account without key", "account-1", "", "valid", false},
		{"account with key", "account-1", "test-token", "valid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := &Registry{}
			state, configured := registry.entryReadiness(t.Context(), CatalogEntry{
				Kind: "cloudflare-workers-ai", RequiresAPIKey: true,
				BaseURL: "https://api.cloudflare.com/client/v4/accounts/" + tc.account + "/ai/v1",
			}, tc.key)
			if state.Configuration != tc.configuration || configured != tc.configured {
				t.Fatalf("readiness = %+v, configured = %v; want configuration %s, configured %v",
					state, configured, tc.configuration, tc.configured)
			}
		})
	}
}

func TestCloudflarePlaceholderWithSavedKeyIsNotAssignable(t *testing.T) {
	catalog := mustCatalogCloneShipToLocal(t, `providers:
  - id: cloudflare-workers-ai-1
    kind: cloudflare-workers-ai
    base_url: https://api.cloudflare.com/client/v4/accounts/YOUR_ACCOUNT_ID/ai/v1
    requires_api_key: true
    models:
      - id: "@cf/meta/llama-3.1-8b-instruct"
`+MinimalShipHTTPRetryYAML)
	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	testutil.FailErr(t, "save credential", creds.Set("cloudflare-workers-ai-1", "test-token"))
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "create registry", err)
	provider := providerMetaByID(t, registry.List(t.Context()), "cloudflare-workers-ai-1")
	if provider.Configured || provider.ReadyToAssign {
		t.Fatalf("placeholder provider is ready: configured=%v, assignable=%v",
			provider.Configured, provider.ReadyToAssign)
	}
	if !provider.CredentialPresent {
		t.Fatal("saved credential must remain visible while account setup is incomplete")
	}
}

func TestAvailabilityStreamPreservesCommittedHistoryAndControls(t *testing.T) {
	var mu sync.Mutex
	var requests [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read provider request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		requests = append(requests, body)
		attempt := len(requests)
		mu.Unlock()
		if attempt <= 12 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"Unavailable"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Complete.\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	provider := openaicompat.New("fixture", server.URL, "", nil).WithHTTPRetry(availabilityTestPolicy())
	request := modelcall.CompletionRequest{Model: "candidate", MaxTokens: 16384, Messages: []api.Message{
		{Role: api.MessageRoleUser, Content: "Apply the requested change."},
		{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{
			ID: "committed-write", Name: "write", Args: map[string]any{"path": "result.txt", "content": "saved"},
		}}},
		{Role: api.MessageRoleTool, Content: "saved", ToolResult: &api.ToolResult{ToolCallID: "committed-write", Content: "saved"}},
	}}
	stream, err := provider.Stream(t.Context(), request)
	testutil.FailErr(t, "recover stream after server errors", err)
	completion, _, err := modelcall.CollectStream(stream)
	testutil.FailErr(t, "collect recovered completion", err)
	mu.Lock()
	defer mu.Unlock()
	if completion.Content != "Complete." || len(requests) != 13 {
		t.Fatalf("content=%q requests=%d", completion.Content, len(requests))
	}
	for _, body := range requests[1:] {
		if !bytes.Equal(body, requests[0]) {
			t.Fatal("availability retry changed the admitted request")
		}
	}
	var wire struct {
		Messages  []json.RawMessage `json:"messages"`
		MaxTokens int               `json:"max_tokens"`
	}
	testutil.FailErr(t, "decode retained request", json.Unmarshal(requests[0], &wire))
	if len(wire.Messages) != 3 || wire.MaxTokens != request.MaxTokens {
		t.Fatalf("history=%d output allowance=%d", len(wire.Messages), wire.MaxTokens)
	}
}

func availabilityTestPolicy() providerretry.ProviderHTTPRetry {
	return providerretry.ProviderHTTPRetry{MaxRetries: 2, MaxWaitMs: 10, BackoffMs: []int{1, 1},
		Statuses: []int{429, 500, 502, 504}, WaitHeaders: []string{"Retry-After"},
		Availability: &providerretry.ProviderAvailabilityRetry{InitialMs: 1, MaxBackoffMs: 2}}
}

func TestLoadProviderConfigRejectsUnknownFields(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{
		config.Providers: "providers:\n  - id: test\n    knid: test\n",
	})
	if _, err := LoadProviderConfig(); err == nil {
		t.Fatal("unknown provider field was accepted")
	}
}

func TestProviderCatalogRejectsUnknownLocalFields(t *testing.T) {
	stageShipProviders(t, "providers: []\n")
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte("providers:\n  - id: test\n    knid: test\n"))
	if _, err := NewProviderCatalogAt(localPath); err == nil {
		t.Fatal("unknown local provider field was accepted")
	}
}

func TestProviderCatalogRejectsLocalRetryProfileWithoutKindTemplate(t *testing.T) {
	stageShipProviders(t, "providers: []\n")
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte("providers:\n  - id: test\n    http_retry_profile: hosted\n"))
	if _, err := NewProviderCatalogAt(localPath); err == nil {
		t.Fatal("local retry profile selection was accepted")
	}
}

// The Ollama kind ships its parser rejection grammars, and a live instance
// built from the catalog carries them into the driver.
func TestOllamaKindAttachesShippedToolCallRejections(t *testing.T) {
	cfg, err := LoadProviderConfig()
	testutil.FailErr(t, "load provider catalog", err)
	ollama := providerByID(cfg.Providers, "ollama")
	if ollama == nil || ollama.ToolCallRejections.Profile != "ollama" || ollama.ToolCallRejections.IsZero() {
		t.Fatalf("ollama kind policy = %+v", ollama)
	}
	for _, provider := range cfg.Providers {
		if provider.ToolCallRejectionProfile != "" && provider.Kind != "ollama" {
			t.Errorf("provider %s declares parser rejections without a driver that reads them", provider.ID)
		}
	}
	entry, err := resolveLocalEntry(ProviderEntry{ID: "desktop", Kind: "ollama", BaseURL: "http://localhost:11434/v1"}, map[string]ProviderEntry{"ollama": *ollama})
	testutil.FailErr(t, "resolve local ollama", err)
	p, err := newProviderForEntry(context.Background(), entry, "", entry.HTTPRetry, nil, nil, nil)
	testutil.FailErr(t, "build ollama driver", err)
	cause := failure.ErrProviderToolCallUnparsed
	if typed := p.Profile().ToolCallRejections.Classify("desktop", "m", "unexpected end of JSON input", true, cause); typed == cause { //nolint:errorlint // identity: an unclassified cause is returned itself
		t.Fatal("driver lacks the kind's parser rejection grammar")
	}
}

func TestToolCallRejectionProfilesBelongToTheKindCatalog(t *testing.T) {
	ship := map[string]ProviderEntry{"ollama": {Kind: "ollama", ToolCallRejectionProfile: "ollama"}}
	if _, err := resolveLocalEntry(ProviderEntry{ID: "desktop", Kind: "ollama", ToolCallRejectionProfile: "custom"}, ship); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched local profile: %v", err)
	}
	if _, err := resolveLocalEntry(ProviderEntry{ID: "other", Kind: "openai", ToolCallRejectionProfile: "ollama"}, ship); err == nil || !strings.Contains(err.Error(), "no provider kind template") {
		t.Fatalf("profile without a kind template: %v", err)
	}
	cfg := ProviderConfig{
		Providers:                 []ProviderEntry{{ID: "ollama", ToolCallRejectionProfile: "missing"}},
		ToolCallRejectionProfiles: map[string]providerprofile.ToolCallRejectionPolicy{},
	}
	if err := resolveProviderToolCallRejectionProfiles(&cfg); err == nil || !strings.Contains(err.Error(), "unknown tool_call_rejection_profile") {
		t.Fatalf("unknown profile: %v", err)
	}
	cfg.ToolCallRejectionProfiles["bad"] = providerprofile.ToolCallRejectionPolicy{}
	if err := resolveProviderToolCallRejectionProfiles(&cfg); err == nil || !strings.Contains(err.Error(), `"bad"`) {
		t.Fatalf("invalid profile: %v", err)
	}
}

func TestProviderCatalogReloadStagesValidationAndReplacesCleanly(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	validV1 := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [reload-probe-v1]
    style: effort_levels
model_cutoff:
  - models: [reload-probe-v1]
    cutoff: "2026-01"
model_prompt_cache:
  - profiles: [openai]
    models: [reload-probe-v1]
    mode: none
provider_capacity:
  retry:
    window_ms: 2000
    initial_backoff_ms: 100
    max_backoff_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	testutil.FailErr(t, "write v1", os.WriteFile(localPath, []byte(validV1), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load v1", err)
	t.Cleanup(func() {
		if kinds, kErr := providerkind.Load(); kErr == nil {
			if cfg, cErr := LoadProviderConfig(); cErr == nil {
				providerprofile.PublishCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)
			}
		}
	})

	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); !ok {
		t.Fatal("v1 thinking rule not active")
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "2026-01" {
		t.Fatalf("v1 cutoff = %q, want 2026-01", got)
	}
	openaiCache := providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheNone {
		t.Fatalf("v1 prompt cache mode = %q, want none", got)
	}
	if cat.CapacityPolicy().Retry.WindowMs != 2000 {
		t.Fatalf("v1 WindowMs = %d, want 2000", cat.CapacityPolicy().Retry.WindowMs)
	}

	// 1. Failed reload (invalid local capacity) must leave ALL last valid behavior intact.
	invalidV2 := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [reload-probe-bad]
    style: effort_levels
model_cutoff:
  - models: [reload-probe-bad]
    cutoff: "2026-02"
model_prompt_cache:
  - profiles: [openai]
    models: [reload-probe-bad]
    mode: none
provider_capacity:
  retry:
    window_ms: -1
`
	testutil.FailErr(t, "write invalid v2", os.WriteFile(localPath, []byte(invalidV2), 0o600))
	if err := cat.Reload(); err == nil {
		t.Fatal("expected Reload error for invalid local capacity")
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-bad"); ok {
		t.Fatal("failed reload leaked thinking rule")
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); !ok {
		t.Fatal("failed reload dropped last valid thinking rule")
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "2026-01" {
		t.Fatalf("failed reload altered cutoff = %q, want 2026-01", got)
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-bad"); got != "" {
		t.Fatalf("failed reload leaked cutoff = %q", got)
	}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheNone {
		t.Fatalf("failed reload altered prompt cache mode = %q, want none", got)
	}
	if got := openaiCache.ForModel("reload-probe-bad").Mode; got != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatalf("failed reload leaked prompt cache mode = %q, want automatic_prefix", got)
	}
	if cat.CapacityPolicy().Retry.WindowMs != 2000 {
		t.Fatalf("failed reload altered WindowMs = %d, want 2000", cat.CapacityPolicy().Retry.WindowMs)
	}

	// 2. Valid replacement clears stale rules from v1 and installs v3.
	validV3 := `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [reload-probe-v3]
    style: adaptive
model_cutoff:
  - models: [reload-probe-v3]
    cutoff: "2026-03"
provider_capacity:
  retry:
    window_ms: 3000
    initial_backoff_ms: 100
    max_backoff_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	testutil.FailErr(t, "write v3", os.WriteFile(localPath, []byte(validV3), 0o600))
	testutil.FailErr(t, "reload v3", cat.Reload())
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); ok {
		t.Fatal("valid replacement inherited stale v1 thinking rule")
	}
	if _, ok := modelinfo.MatchThinkingRuleFor(providerkind.ModelIDNamespaceNone, "reload-probe-v3"); !ok {
		t.Fatal("v3 thinking rule not active")
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v1"); got != "" {
		t.Fatalf("valid replacement inherited stale v1 cutoff = %q", got)
	}
	if got := providerprofile.ActiveCatalogRules().ResolveModelCutoffFor(providerkind.ModelIDNamespaceNone, "reload-probe-v3"); got != "2026-03" {
		t.Fatalf("v3 cutoff = %q, want 2026-03", got)
	}
	if got := openaiCache.ForModel("reload-probe-v1").Mode; got != providerprofile.PromptCacheAutomaticPrefix {
		t.Fatalf("valid replacement inherited stale v1 prompt cache rule: got %q, want automatic_prefix", got)
	}
	if cat.CapacityPolicy().Retry.WindowMs != 3000 {
		t.Fatalf("v3 WindowMs = %d, want 3000", cat.CapacityPolicy().Retry.WindowMs)
	}
}

func TestModelInfoEmptyNamespaceDeclarationClearsStaleNamespaces(t *testing.T) {
	prevSnap := modelinfo.ActiveCatalogSnapshot()
	t.Cleanup(func() {
		if prevSnap != nil {
			modelinfo.StoreCatalogSnapshot(prevSnap)
		}
	})

	modelinfo.StoreCatalogSnapshot(modelinfo.NewCatalogSnapshot(
		[]providerkind.ModelIDNamespace{providerkind.ModelIDNamespaceVendorSlash},
		[]modelinfo.ThinkingRule{{Models: []string{"ns-probe"}, Style: "effort_levels"}},
		nil,
	))
	if _, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("anthropic/ns-probe"); !ok {
		t.Fatal("expected vendor_slash namespace to strip before empty replacement")
	}

	// Explicit non-nil empty namespace list must NOT inherit stale namespaces or defaults.
	modelinfo.StoreCatalogSnapshot(modelinfo.NewCatalogSnapshot(
		[]providerkind.ModelIDNamespace{},
		[]modelinfo.ThinkingRule{{Models: []string{"ns-probe"}, Style: "effort_levels"}},
		nil,
	))
	if got := modelinfo.ActiveModelIDNamespaces(); len(got) != 0 {
		t.Fatalf("empty namespace declaration returned %v, want empty", got)
	}
	if _, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("anthropic/ns-probe"); ok {
		t.Fatal("empty namespace declaration still stripped vendor_slash")
	}
	if _, ok := modelinfo.ActiveCatalogSnapshot().MatchThinkingRule("ns-probe"); !ok {
		t.Fatal("bare model ID failed under empty namespace declaration")
	}

	// Nil resets to declared defaults.
	modelinfo.StoreCatalogSnapshot(modelinfo.NewCatalogSnapshot(nil, nil, nil))
	if !slices.Equal(modelinfo.ActiveModelIDNamespaces(), modelinfo.DeclaredModelIDNamespaces()) {
		t.Fatalf("nil reset = %v, want %v", modelinfo.ActiveModelIDNamespaces(), modelinfo.DeclaredModelIDNamespaces())
	}
}

const (
	reloadRaceRevA = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe]
    style: none
    continuation_policy: strip_reasoning
model_cutoff:
  - models: [race-probe]
    cutoff: "2026-01"
model_prompt_cache:
  - profiles: [openai]
    models: [race-probe]
    mode: none
provider_capacity:
  retry:
    window_ms: 2000
    initial_backoff_ms: 100
    max_backoff_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	reloadRaceRevB = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe]
    style: thinking_type
    continuation_policy: retain_blocks
model_cutoff:
  - models: [race-probe]
    cutoff: "2026-02"
model_prompt_cache:
  - profiles: [openai]
    models: [race-probe]
    mode: automatic_prefix
    retention: 24h
provider_capacity:
  retry:
    window_ms: 3000
    initial_backoff_ms: 100
    max_backoff_ms: 500
  cooldown:
    overloaded_ms: 1000
`
	// reloadRaceRevC removes all local overrides (thinking, cutoff, prompt_cache, capacity).
	reloadRaceRevC = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
`
	reloadRaceRejected = `providers:
  - id: openai-1
    kind: openai
    base_url: https://api.openai.com/v1
model_thinking:
  - models: [race-probe]
    style: none
    continuation_policy: strip_reasoning
model_cutoff:
  - models: [race-probe]
    cutoff: "2026-09"
model_prompt_cache:
  - profiles: [openai]
    models: [race-probe]
    mode: automatic_prefix
    retention: 1h
provider_capacity:
  retry:
    window_ms: -1
`
)

type reloadObservedTuple struct {
	reasoningEffort      string
	thinkingType         string
	promptCacheKey       string
	promptCacheRetention string
	replayedReasoning    bool
}

func restoreBundledCatalogRules(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if kinds, kErr := providerkind.Load(); kErr == nil {
			if cfg, cErr := LoadProviderConfig(); cErr == nil {
				providerprofile.PublishCatalogRules(kinds.ModelIDNamespaces(), cfg.ModelThinking, cfg.ModelCutoff, cfg.ModelPromptCache)
			}
		}
	})
}

func newWireEchoServer(t *testing.T, id string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		resp := struct {
			ID      string `json:"id"`
			Choices []struct {
				Index   int `json:"index"`
				Message struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}{
			ID: id,
			Choices: []struct {
				Index   int `json:"index"`
				Message struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"message"`
				FinishReason string `json:"finish_reason"`
			}{{
				Index: 0,
				Message: struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				}{Role: "assistant", Content: string(body)},
				FinishReason: "stop",
			}},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func reloadProbeRequest(model, sessionID string) modelcall.CompletionRequest {
	return modelcall.CompletionRequest{
		Model: model,
		Think: modelcall.ThinkMedium,
		Debug: modelcall.RequestDebug{SessionID: sessionID},
		Messages: []api.Message{
			{Role: api.MessageRoleUser, Content: "first", PromptCacheBreakpoint: api.PromptCacheTierStanding},
			{
				Role:    api.MessageRoleAssistant,
				Content: "working",
				ModelReasoning: &api.ModelReasoning{
					ProviderID: "openai-1",
					Model:      model,
					Text:       "prior thought",
				},
			},
			{Role: api.MessageRoleUser, Content: "continue"},
		},
	}
}

func decodeReloadWireTuple(raw string) (reloadObservedTuple, error) {
	var wire struct {
		ReasoningEffort string `json:"reasoning_effort"`
		Thinking        *struct {
			Type string `json:"type"`
		} `json:"thinking"`
		PromptCacheKey       string `json:"prompt_cache_key"`
		PromptCacheRetention string `json:"prompt_cache_retention"`
		Messages             []struct {
			Role             string `json:"role"`
			ReasoningContent string `json:"reasoning_content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &wire); err != nil {
		return reloadObservedTuple{}, err
	}
	var thinkType string
	if wire.Thinking != nil {
		thinkType = wire.Thinking.Type
	}
	replayed := false
	for _, m := range wire.Messages {
		if m.Role == "assistant" && m.ReasoningContent == "prior thought" {
			replayed = true
		}
	}
	return reloadObservedTuple{
		reasoningEffort:      wire.ReasoningEffort,
		thinkingType:         thinkType,
		promptCacheKey:       wire.PromptCacheKey,
		promptCacheRetention: wire.PromptCacheRetention,
		replayedReasoning:    replayed,
	}, nil
}

func TestProviderCatalogReloadConcurrentReads(t *testing.T) {
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	testutil.FailErr(t, "write revA", os.WriteFile(localPath, []byte(reloadRaceRevA), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load revA", err)
	restoreBundledCatalogRules(t)

	srv := newWireEchoServer(t, "chatcmpl-race")
	entry, ok := cat.Get("openai-1")
	if !ok {
		t.Fatal("missing openai-1 entry after initial load")
	}
	prof := providerprofile.OpenAI()
	prof.ReasoningWire = providerprofile.ReasoningWireContent
	provider := openaicompat.New("openai-1", srv.URL, "test-key", nil).
		WithProfile(prof).
		WithPromptCache(entry.PromptCache)

	validTuples := map[reloadObservedTuple]string{
		{reasoningEffort: "", thinkingType: "", promptCacheKey: "", promptCacheRetention: "", replayedReasoning: false}:                   "revA",
		{reasoningEffort: "", thinkingType: "enabled", promptCacheKey: "sess-race", promptCacheRetention: "24h", replayedReasoning: true}: "revB",
		{reasoningEffort: "medium", thinkingType: "", promptCacheKey: "sess-race", promptCacheRetention: "", replayedReasoning: true}:     "revC",
	}
	readTuple := func() reloadObservedTuple {
		comp, err := provider.Complete(t.Context(), reloadProbeRequest("race-probe", "sess-race"))
		if err != nil {
			t.Errorf("provider.Complete failed: %v", err)
			return reloadObservedTuple{}
		}
		got, err := decodeReloadWireTuple(comp.Content)
		if err != nil {
			t.Errorf("unmarshal wire body: %v", err)
			return reloadObservedTuple{}
		}
		return got
	}

	var (
		mu       sync.Mutex
		seenRevs = make(map[string]int)
		badTuple *reloadObservedTuple
		started  sync.WaitGroup
		wg       sync.WaitGroup
		stopOnce sync.Once
	)
	done := make(chan struct{})
	stopReaders := func() {
		stopOnce.Do(func() {
			close(done)
			wg.Wait()
		})
	}
	// Registered after newWireEchoServer's t.Cleanup(srv.Close), so LIFO
	// cleanup always stops and joins readers before srv.Close() even on t.Fatal.
	t.Cleanup(stopReaders)
	const readers = 4
	started.Add(readers)
	for range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			first := true
			for {
				got := readTuple()
				mu.Lock()
				if name, ok := validTuples[got]; ok {
					seenRevs[name]++
				} else if badTuple == nil {
					cp := got
					badTuple = &cp
				}
				mu.Unlock()
				if first {
					first = false
					started.Done()
				}
				select {
				case <-done:
					return
				default:
				}
			}
		}()
	}
	started.Wait()

	steps := []struct {
		name    string
		yaml    string
		wantErr bool
		wantRev string
	}{
		{"rejected-after-A", reloadRaceRejected, true, "revA"},
		{"revB", reloadRaceRevB, false, "revB"},
		{"rejected-after-B", reloadRaceRejected, true, "revB"},
		{"revC-overrides-removed", reloadRaceRevC, false, "revC"},
		{"rejected-after-C", reloadRaceRejected, true, "revC"},
		{"revA-again", reloadRaceRevA, false, "revA"},
		{"revB-again", reloadRaceRevB, false, "revB"},
		{"revC-final", reloadRaceRevC, false, "revC"},
	}
	for _, step := range steps {
		testutil.FailErr(t, "write "+step.name, os.WriteFile(localPath, []byte(step.yaml), 0o600))
		err := cat.Reload()
		if step.wantErr {
			if err == nil {
				t.Fatalf("%s: expected reload error, got nil", step.name)
			}
		} else {
			testutil.FailErr(t, "reload "+step.name, err)
		}
		got := readTuple()
		name, ok := validTuples[got]
		if !ok || name != step.wantRev {
			t.Fatalf("post-%s revision = %q (ok=%v, tuple=%+v), want %s", step.name, name, ok, got, step.wantRev)
		}
		mu.Lock()
		seenRevs[name]++
		mu.Unlock()
	}
	stopReaders()

	if badTuple != nil {
		t.Fatalf("concurrent reader observed mixed or rejected revision tuple: %+v", *badTuple)
	}
	for _, want := range []string{"revA", "revB", "revC"} {
		if seenRevs[want] == 0 {
			t.Fatalf("never observed valid complete revision %s (seen=%v)", want, seenRevs)
		}
	}
}

func TestRoutedCallStaysOnRegistrySnapshotRevisionAcrossCatalogReload(t *testing.T) {
	t.Setenv("PW_TEST_COHERENCE_KEY", "test-key")
	srv := newWireEchoServer(t, "chatcmpl-coherence")

	revA := fmt.Sprintf(`providers:
  - id: openai-1
    kind: openai
    base_url: %s
    api_key_env: PW_TEST_COHERENCE_KEY
    reasoning_wire: reasoning_content
model_thinking:
  - models: [coherence-probe]
    style: none
    continuation_policy: strip_reasoning
model_prompt_cache:
  - profiles: [openai]
    models: [coherence-probe]
    mode: none
`, srv.URL)
	revB := fmt.Sprintf(`providers:
  - id: openai-1
    kind: openai
    base_url: %s
    api_key_env: PW_TEST_COHERENCE_KEY
    reasoning_wire: reasoning_content
model_thinking:
  - models: [coherence-probe]
    style: thinking_type
    continuation_policy: retain_blocks
model_prompt_cache:
  - profiles: [openai]
    models: [coherence-probe]
    mode: automatic_prefix
    retention: 24h
`, srv.URL)

	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	testutil.FailErr(t, "write revA", os.WriteFile(localPath, []byte(revA), 0o600))
	cat, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load revA", err)
	restoreBundledCatalogRules(t)

	reg, err := NewRegistry(t.Context(), cat, nil, nil)
	testutil.FailErr(t, "new registry", err)
	defer reg.Close(t.Context())
	reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))

	// Reload catalog to revB BEFORE rebuilding reg: ActiveCatalogRules is now revB,
	// while reg's snapshot (route planning + routed provider) is still revA.
	testutil.FailErr(t, "write revB", os.WriteFile(localPath, []byte(revB), 0o600))
	testutil.FailErr(t, "reload catalog to revB", cat.Reload())

	plannedA, ok := reg.PromptCachePolicy("openai-1", "coherence-probe")
	if !ok || plannedA.Mode != providerprofile.PromptCacheNone {
		t.Fatalf("planned policy before registry rebuild = (%+v, %v), want revA mode=none", plannedA, ok)
	}
	if activeB := providerprofile.ActiveCatalogRules().PromptCacheForModel(providerprofile.PromptCachePolicy{Profile: "openai", Mode: providerprofile.PromptCacheAutomaticPrefix}, "coherence-probe"); activeB.Retention != "24h" {
		t.Fatalf("active catalog rules after cat.Reload = %+v, want revB retention=24h", activeB)
	}

	req := reloadProbeRequest("coherence-probe", "sess-coherence")

	// Routed call before registry rebuild MUST encode revA (matching route planning), NOT revB.
	pA, err := reg.Get("openai-1")
	testutil.FailErr(t, "routed provider revA", err)
	compA, err := pA.Complete(t.Context(), req)
	testutil.FailErr(t, "complete revA", err)
	gotA, err := decodeReloadWireTuple(compA.Content)
	testutil.FailErr(t, "decode revA wire", err)
	if gotA != (reloadObservedTuple{}) {
		t.Fatalf("routed call diverged from registry snapshot revA: got=%+v", gotA)
	}

	// After reg.Reload rebuilds the registry snapshot to revB, both route planning and wire encoding move to revB together.
	testutil.FailErr(t, "reload registry to revB", reg.Reload(t.Context()))
	plannedB, ok := reg.PromptCachePolicy("openai-1", "coherence-probe")
	if !ok || plannedB.Mode != providerprofile.PromptCacheAutomaticPrefix || plannedB.Retention != "24h" {
		t.Fatalf("planned policy after registry rebuild = (%+v, %v), want revB automatic_prefix/24h", plannedB, ok)
	}
	pB, err := reg.Get("openai-1")
	testutil.FailErr(t, "routed provider revB", err)
	compB, err := pB.Complete(t.Context(), req)
	testutil.FailErr(t, "complete revB", err)
	gotB, err := decodeReloadWireTuple(compB.Content)
	testutil.FailErr(t, "decode revB wire", err)
	wantB := reloadObservedTuple{
		thinkingType:         "enabled",
		promptCacheKey:       "sess-coherence",
		promptCacheRetention: "24h",
		replayedReasoning:    true,
	}
	if gotB != wantB {
		t.Fatalf("routed call after registry rebuild did not encode revB: got=%+v want=%+v", gotB, wantB)
	}
}

// releasedKeyNode is one key of a document built from released key paths.
type releasedKeyNode struct {
	goType    string
	container string // "[]", "{}" or ""
	order     []string
	children  map[string]*releasedKeyNode
}

func (n *releasedKeyNode) child(name string) *releasedKeyNode {
	if n.children == nil {
		n.children = map[string]*releasedKeyNode{}
	}
	c, ok := n.children[name]
	if !ok {
		c = &releasedKeyNode{}
		n.children[name] = c
		n.order = append(n.order, name)
	}
	return c
}

func readReleasedLocalProviderKeys(t *testing.T) (*releasedKeyNode, int) {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "released-local-providers-keys.tsv"))
	testutil.FailErr(t, "open released keys", err)
	defer f.Close()
	root := &releasedKeyNode{}
	count := 0
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		path, goType, ok := strings.Cut(line, "\t")
		if !ok || !strings.HasPrefix(path, ".") {
			t.Fatalf("malformed released key line %q", line)
		}
		node := root
		segments := strings.Split(strings.TrimPrefix(path, "."), ".")
		for i, segment := range segments {
			name, container := segment, ""
			for _, suffix := range []string{"[]", "{}"} {
				if strings.HasSuffix(segment, suffix) {
					name, container = strings.TrimSuffix(segment, suffix), suffix
				}
			}
			node = node.child(name)
			if container != "" {
				node.container = container
			}
			if i == len(segments)-1 {
				node.goType = goType
			}
		}
		count++
	}
	testutil.FailErr(t, "read released keys", scanner.Err())
	return root, count
}

// yaml renders a node with one representative value per key.
func (n *releasedKeyNode) yaml() *yaml.Node {
	if len(n.children) == 0 {
		return releasedLeaf(n.goType)
	}
	fields := &yaml.Node{Kind: yaml.MappingNode}
	for _, name := range n.order {
		fields.Content = append(fields.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: name}, n.children[name].yaml())
	}
	switch n.container {
	case "[]":
		return &yaml.Node{Kind: yaml.SequenceNode, Content: []*yaml.Node{fields}}
	case "{}":
		return &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Value: "released"}, fields,
		}}
	}
	return fields
}

func releasedLeaf(goType string) *yaml.Node {
	goType = strings.TrimLeft(goType, "*")
	switch {
	case strings.HasPrefix(goType, "[]"):
		return &yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle}
	case strings.HasPrefix(goType, "map["):
		return &yaml.Node{Kind: yaml.MappingNode, Style: yaml.FlowStyle}
	case goType == "int" || goType == "float64":
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "0"}
	case goType == "bool":
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"}
	case goType == "providerprofile.CacheDuration":
		return &yaml.Node{Kind: yaml.ScalarNode, Value: "5m"}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ""}
}

// Every key a published release let a local providers file carry still
// decodes under the strict device decoder, so an upgraded device keeps its
// providers. Each retired key is removed with exactly one notice.
func TestReleasedLocalProviderKeysStillDecode(t *testing.T) {
	root, count := readReleasedLocalProviderKeys(t)
	if count == 0 {
		t.Fatal("no released local provider keys recorded")
	}
	doc := &yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{root.yaml()}}
	notices := stripRetiredKeys(doc, retiredProviderConfigKeys)
	seen := map[string]int{}
	for _, notice := range notices {
		seen[notice.Key.Path]++
	}
	for _, key := range retiredProviderConfigKeys {
		if seen[key.Path] != 1 {
			t.Fatalf("retired key %s produced %d notices from the released corpus, want 1", key.Path, seen[key.Path])
		}
	}
	stripped, err := yaml.Marshal(doc)
	testutil.FailErr(t, "render released keys", err)
	if _, err := strictDecodeProviderConfig(stripped); err != nil {
		t.Fatalf("a released local providers key is neither decoded nor retired: %v\n%s", err, stripped)
	}
}

// releasedLocalProviders is the shape a v1.0.2 device file took: a complete
// inline http_retry whose capacity block carried its own schedule, and a
// turn-level hold beside the slot cooldown.
const releasedLocalProviders = `provider_capacity:
  hold:
    max_holds: 2
    wait_ms: [20000, 20000]
    max_wait_ms: 45000
  cooldown:
    overloaded_ms: 30000
    silent_ms: 60000
providers:
  - id: anthropic-direct
    kind: anthropic
    base_url: https://api.anthropic.com
    api_key_env: ANTHROPIC_API_KEY
    models:
      - id: claude-released
        context_length: 200000
    http_retry:
      rate_limit:
        adaptive: true
        scope: provider
        initial_ms: 5000
        max_backoff_ms: 300000
        recovery_successes: 4
      max_retries: 2
      max_wait_ms: 60000
      backoff_ms: [1000, 2000]
      statuses: [429, 500, 502, 504]
      wait_headers: [Retry-After]
      capacity:
        max_retries: 2
        max_wait_ms: 60000
        backoff_ms: [2000, 8000]
        statuses: [503, 529]
        wait_headers: [Retry-After]
`

// A released device file loads through the catalog and resolves the same
// providers and capacity policy as the file without its retired keys.
func TestReleasedLocalProvidersResolveAsWithoutRetiredKeys(t *testing.T) {
	without := releasedLocalProviders
	for _, retired := range []string{
		"  hold:\n    max_holds: 2\n    wait_ms: [20000, 20000]\n    max_wait_ms: 45000\n",
		"        max_retries: 2\n        max_wait_ms: 60000\n        backoff_ms: [2000, 8000]\n",
	} {
		if !strings.Contains(without, retired) {
			t.Fatalf("released fixture lacks %q", retired)
		}
		without = strings.Replace(without, retired, "", 1)
	}
	releasedPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	load := func(localPath, body string) *ProviderCatalog {
		t.Helper()
		writeProvidersLocal(t, localPath, []byte(body))
		catalog, err := NewProviderCatalogAt(localPath)
		testutil.FailErr(t, "load local providers", err)
		return catalog
	}
	_, notices, err := decodeDeviceProviderConfig([]byte(releasedLocalProviders))
	testutil.FailErr(t, "decode released file", err)
	var locations []string
	for _, notice := range notices {
		if notice.Key.Successor != "provider_capacity.retry" {
			t.Fatalf("notice %+v names successor %q", notice, notice.Key.Successor)
		}
		locations = append(locations, notice.Location)
	}
	wantLocations := []string{
		"provider_capacity.hold",
		"providers[0].http_retry.capacity.max_retries",
		"providers[0].http_retry.capacity.max_wait_ms",
		"providers[0].http_retry.capacity.backoff_ms",
	}
	if !reflect.DeepEqual(locations, wantLocations) {
		t.Fatalf("retired key notices = %v, want %v", locations, wantLocations)
	}
	if _, none, err := decodeDeviceProviderConfig([]byte(without)); err != nil || len(none) != 0 {
		t.Fatalf("current file notices = %v, %v", none, err)
	}

	released := load(releasedPath, releasedLocalProviders)
	current := load(filepath.Join(t.TempDir(), "providers.local.yaml"), without)
	if got, want := released.CapacityPolicy(), current.CapacityPolicy(); !reflect.DeepEqual(got, want) {
		t.Fatalf("capacity policy with retired keys = %+v, without = %+v", got, want)
	}
	if got, want := released.List(), current.List(); !reflect.DeepEqual(got, want) {
		t.Fatalf("providers with retired keys = %+v, without = %+v", got, want)
	}
	entry, ok := released.Get("anthropic-direct")
	if !ok || entry.HTTPRetry.Capacity == nil || !entry.HTTPRetry.Capacity.AllowsStatus(529) {
		t.Fatalf("released capacity mapping = %+v", entry.HTTPRetry.Capacity)
	}

	// Storing an instance rewrites the file without the retired keys.
	stored, _, err := decodeDeviceProviderConfig([]byte(releasedLocalProviders))
	testutil.FailErr(t, "decode released file", err)
	testutil.FailErr(t, "store instance", released.Put(stored.Providers[0]))
	rewritten, err := os.ReadFile(releasedPath)
	testutil.FailErr(t, "read rewritten file", err)
	var keys struct {
		ProviderCapacity map[string]any `yaml:"provider_capacity"`
		Providers        []struct {
			HTTPRetry struct {
				Capacity map[string]any `yaml:"capacity"`
			} `yaml:"http_retry"`
		} `yaml:"providers"`
	}
	testutil.FailErr(t, "parse rewritten file", yaml.Unmarshal(rewritten, &keys))
	if _, ok := keys.ProviderCapacity["hold"]; ok || len(keys.ProviderCapacity) == 0 {
		t.Fatalf("rewritten provider_capacity = %v", keys.ProviderCapacity)
	}
	if len(keys.Providers) != 1 {
		t.Fatalf("rewritten providers = %+v", keys.Providers)
	}
	for _, retired := range []string{"max_retries", "max_wait_ms", "backoff_ms"} {
		if _, ok := keys.Providers[0].HTTPRetry.Capacity[retired]; ok {
			t.Fatalf("rewritten capacity mapping keeps %s: %v", retired, keys.Providers[0].HTTPRetry.Capacity)
		}
	}
}
