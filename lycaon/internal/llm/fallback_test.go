package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProviderUnconfiguredFailsWithoutMockEnv(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")

	fallback := NewMockProvider(mockConfigForTest(t))
	client := NewRoutingClient(nil, nil, fallback, nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "failing", Model: "gpt-4o"}, nil
	})

	_, err := client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	if err == nil {
		t.Fatal("expected error when provider is not configured")
	}
	if _, ok := failure.AsProviderNotConfigured(err); !ok {
		t.Fatalf("expected provider not configured, got %v", err)
	}
}

func TestRoutingClientIgnoresWiredMockWithoutEnv(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")

	mock := NewMockProvider(mockConfigForTest(t))
	client := NewRoutingClient(nil, nil, mock, nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "needs-key", Model: "gpt-4o"}, nil
	})

	_, err := client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	if err == nil {
		t.Fatal("expected error, not mock completion")
	}
	if _, ok := failure.AsProviderNotConfigured(err); !ok {
		t.Fatalf("expected provider not configured, got %v", err)
	}
}

func TestRoutingClientRegistryUnconfiguredProvider(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("OPENAI_API_KEY", "")

	tmp := t.TempDir()
	shipYAML := `providers:
  - id: openai-compatible
    base_url: https://api.openai.com/v1
    api_key_env: OPENAI_API_KEY
    models:
      - id: gpt-4o
    http_retry:
      max_retries: 1
      max_wait_ms: 1000
      backoff_ms: [1]
      statuses: [429]
      wait_headers: [Retry-After]
`
	stageShipProviders(t, shipYAML)
	localPath := filepath.Join(tmp, "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte(shipYAML))
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "NewProviderCatalogAt failed", err)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)

	mock := NewMockProvider(mockConfigForTest(t))
	client := NewRoutingClient(registry, nil, mock, nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "openai-compatible", Model: "gpt-4o"}, nil
	})

	_, err = client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	if err == nil {
		t.Fatal("expected error for unconfigured openai-compatible")
	}
	pe, ok := failure.AsProviderNotConfigured(err)
	if !ok {
		t.Fatalf("expected provider not configured, got %v", err)
	}
	if pe.ProviderID != "openai-compatible" {
		t.Fatalf("provider id = %q", pe.ProviderID)
	}
}

func TestStreamUnconfiguredProviderFails(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "")

	client := NewRoutingClient(nil, nil, NewMockProvider(mockConfigForTest(t)), nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "missing", Model: "gpt-4o"}, nil
	})
	_, err := client.Stream(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	if err == nil {
		t.Fatal("expected stream error")
	}
	if _, ok := failure.AsProviderNotConfigured(err); !ok {
		t.Fatalf("expected provider not configured, got %v", err)
	}
}

func TestRoutingClientMockOnlyEnv(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")

	mock := NewMockProvider(mockConfigForTest(t))
	client := NewRoutingClient(nil, nil, mock, nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "ollama", Model: "llama3.1"}, nil
	})

	completion, err := client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	testutil.FailErr(t, "client.Complete failed", err)
	if completion == nil || completion.Content == "" {
		t.Fatal("expected mock completion")
	}
	if completion.ProviderID != "mock" || completion.Model != "mock" || !completion.Fallback {
		t.Fatalf("completion meta = %+v", completion)
	}
}

func TestRoutingClientMockStreamCarriesFallbackSelection(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")

	mock := NewMockProvider(mockConfigForTest(t))
	client := NewRoutingClient(nil, nil, mock, nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "configured", Model: "configured"}, nil
	})
	ch, err := client.Stream(t.Context(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	testutil.FailErr(t, "Stream", err)
	completion, _, err := modelcall.CollectStream(ch)
	testutil.FailErr(t, "CollectStream", err)
	if completion.ProviderID != "mock" || completion.Model != "mock" || !completion.Fallback {
		t.Fatalf("completion meta = %+v", completion)
	}
}

func TestConfiguredProviderEmptyResponseFails(t *testing.T) {
	// Disable development routing for this provider test.
	t.Setenv("LYCAON_LLM_MOCK", "")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"empty-1","choices":[{"message":{"role":"assistant","content":""},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	tmp := t.TempDir()
	shipYAML := fmt.Sprintf(`providers:
  - id: empty-provider
    kind: openai-compatible
    base_url: %s
    api_key_env: ""
    models:
      - id: test-model
    http_retry:
      max_retries: 0
      max_wait_ms: 1000
      backoff_ms: [1]
      statuses: [429]
      wait_headers: [Retry-After]
`, srv.URL)
	stageShipProviders(t, shipYAML)
	localPath := filepath.Join(tmp, "providers.local.yaml")
	writeProvidersLocal(t, localPath, []byte(shipYAML))
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "NewProviderCatalogAt failed", err)
	registry, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(tmp, "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "NewRegistry failed", err)

	fallback := NewMockProvider(mockConfigForTest(t))
	client := NewRoutingClient(registry, nil, fallback, nil, nil, nil, func(context.Context) (*ModelSelection, error) {
		return &ModelSelection{ProviderID: "empty-provider", Model: "test-model"}, nil
	})

	_, err = client.Complete(context.Background(), modelcall.CompletionRequest{
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "hello"}},
	})
	if hits.Load() == 0 {
		t.Fatal("empty-response server was never reached")
	}
	var emptyErr *failure.ProviderEmptyCompletionError
	if !errors.As(err, &emptyErr) {
		t.Fatalf("Complete err = %v, want ProviderEmptyCompletionError", err)
	}
}

func mockConfigForTest(t *testing.T) *MockConfig {
	t.Helper()
	cfg, err := LoadMockConfig()
	if err != nil {
		t.Fatalf("load mock config: %v", err)
	}
	return cfg
}
