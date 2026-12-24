//go:build integration

package sessioncontracts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/cost/costtest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProviderPromptAgainstStubBackend(t *testing.T) {
	sessionFixture := storetest.New(t)

	// Disable mock routing so the request reaches the stub backend.
	t.Setenv("LYCAON_LLM_MOCK", "")
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]any{"role": "assistant", "content": "Provider response"}},
			},
			"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2},
		})
	}))
	defer mockServer.Close()

	tmp := t.TempDir()
	providersYAML := "providers:\n  - id: test-openai\n    kind: openai-compatible\n    base_url: " + mockServer.URL + "\n    api_key_env: TEST_PHASE04_KEY\n    models:\n      - id: gpt-test\n        input_per_1k: 0.001\n        output_per_1k: 0.002\n        currency: USD\n" + contractfixture.MinimalShipHTTPRetryYAML
	configtest.Overlay(t, map[config.Rel]string{config.Providers: configtest.ShipProviders(t, providersYAML)})
	localProviders := filepath.Join(tmp, "providers.local.yaml")
	if err := os.WriteFile(localProviders, []byte(providersYAML), 0o644); err != nil {
		testutil.FailErr(t, "write providers.local", err)
	}

	catalog, err := llm.NewProviderCatalogAt(localProviders)
	testutil.FailErr(t, "llm.NewProviderCatalogAt failed", err)
	creds := credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age"))
	if err := creds.Set("test-openai", "test-key"); err != nil {
		testutil.FailErr(t, "creds.Set failed", err)
	}
	registry, err := llm.NewRegistry(t.Context(), catalog, creds, nil)
	if err == nil {
		registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "llm.NewRegistry failed", err)
	policy, err := llm.NewPolicyStoreAt(filepath.Join(tmp, "model-policy.yaml"))
	testutil.FailErr(t, "llm.NewPolicyStoreAt failed", err)
	policy.Update(llm.SettingsScopeGlobal, "", testutil.SetTo(llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "test-openai", Model: "gpt-test"},
		Lite:        llm.ModelRef{ProviderID: "test-openai", Model: "gpt-test"},
	}))

	svc := &llm.Service{
		Catalog:     catalog,
		Credentials: creds,
		Registry:    registry,
		Policy:      policy,
		Router:      llm.NewStaticModelRouter(policy),
		Mock:        llm.NewMockProvider(contractfixture.TestMockConfig(t)),
	}

	tracker := costtest.NewTracker(t, cost.NoopPricer{})
	store := sessionFixture
	mock := llm.NewMockProvider(contractfixture.TestMockConfig(t))
	mgr := session.NewHost(store, session.Models{Client: mock, Provider: svc, Limits: settings.DefaultSessionLimits(), Cost: tracker}, toolstest.NewRegistry())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: store, Projects: project.NewSQLRegistry(sessionFixture.DB()), Sessions: mgr}, Providers: hostapi.ProvidersDependencies{LLM: svc}}), nil, hostapi.TestAPIToken)
	baseURL := contractfixture.StartTestHTTPServer(t, srv)

	dir := t.TempDir()
	sess := contractfixture.CreateTestSession(t, baseURL, dir)
	contractfixture.AcceptPrompt(t, baseURL, sess.ID, "hello")
	_, streamURL := contractfixture.WaitForAssistantStream(t, baseURL, sess.ID)

	content, sawDone := contractfixture.ReadSSEStream(t, baseURL+streamURL)
	if !sawDone {
		t.Fatal("expected done chunk")
	}
	if !strings.Contains(content, "Provider response") {
		t.Fatalf("stream content = %q", content)
	}

	summary, err := tracker.Summary(t.Context(), wire.CostScopeSession, sess.ID, "")
	testutil.FailErr(t, "tracker.Summary failed", err)
	if summary.TokenTotals.Prompt+summary.TokenTotals.Completion < 5 {
		t.Fatalf("expected usage recorded, got %+v", summary)
	}
}

func TestProductionPromptWithoutProvider(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("TEST_PHASE04_KEY", "")

	tmp := t.TempDir()
	providersYAML := `providers:
  - id: test-openai
    kind: openai-compatible
    base_url: https://example.invalid/v1
    api_key_env: TEST_PHASE04_KEY
    models:
      - id: gpt-test
    http_retry:
      max_retries: 1
      max_wait_ms: 1000
      backoff_ms: [1]
      statuses: [429]
      wait_headers: [Retry-After]
`
	configtest.Overlay(t, map[config.Rel]string{config.Providers: configtest.ShipProviders(t, providersYAML)})
	policyYAML := `coordinator:
  provider_id: test-openai
  model: gpt-test
lite:
  provider_id: test-openai
  model: gpt-test
agent_pool:
  selection: round_robin
  models: []
`
	configtest.Overlay(t, map[config.Rel]string{config.ModelPolicy: policyYAML})

	catalog, err := llm.NewProviderCatalogAt(filepath.Join(tmp, "providers.local.yaml"))
	testutil.FailErr(t, "llm.NewProviderCatalogAt failed", err)
	registry, err := llm.NewRegistry(t.Context(), catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "llm.NewRegistry failed", err)
	policy, err := llm.NewPolicyStoreAt(filepath.Join(tmp, "global-policy.yaml"))
	testutil.FailErr(t, "llm.NewPolicyStoreAt failed", err)

	svc := &llm.Service{
		Catalog:     catalog,
		Credentials: credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")),
		Registry:    registry,
		Policy:      policy,
		Router:      llm.NewStaticModelRouter(policy),
	}

	store := sessionFixture
	mgr := session.NewHost(store, session.Models{Client: nil, Provider: svc, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{Core: hostapi.CoreDependencies{Store: store, Projects: project.NewSQLRegistry(sessionFixture.DB()), Sessions: mgr}, Providers: hostapi.ProvidersDependencies{LLM: svc}}), nil, hostapi.TestAPIToken)
	baseURL := contractfixture.StartTestHTTPServer(t, srv)

	dir := t.TempDir()
	sess := contractfixture.CreateTestSession(t, baseURL, dir)

	contractfixture.AcceptPrompt(t, baseURL, sess.ID, "hello")
	contractfixture.WaitForSessionIdle(t, baseURL, sess.ID)

	msgs := contractfixture.GetSessionMessages(t, baseURL, sess.ID)
	var visible []wire.Message
	for _, msg := range msgs {
		if !wire.IsInternalTranscriptMessage(msg) {
			visible = append(visible, msg)
		}
	}
	if len(visible) != 1 || visible[0].Role != wire.MessageRoleUser || visible[0].Content != "hello" {
		t.Fatalf("visible messages = %+v, want submitted user message only", visible)
	}
}
