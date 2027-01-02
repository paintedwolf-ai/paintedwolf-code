package modeladmin

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

const patchRoundtripShipYAML = `providers:
  - id: anthropic
    kind: anthropic
    label: Anthropic
    base_url: https://api.anthropic.com
    endpoint_style: url
    api_key_env: ANTHROPIC_API_KEY
    ambient_auth: aws-sdk-chain
    local_free: true
    platforms: [macos, linux]
    http_retry_profile: hosted
    prompt_cache_profile: anthropic
    tool_call_rejection_profile: parser
    models:
      - id: claude-sonnet-4-6
http_retry_profiles:
  hosted:
    service_class: hosted
    http_retry:
      max_retries: 2
      max_wait_ms: 10000
      backoff_ms: [100, 200]
      statuses: [429, 500, 502, 504]
      wait_headers: [Retry-After]
      capacity:
        statuses: [503]
        wait_headers: [Retry-After]
prompt_cache_profiles:
  anthropic:
    mode: automatic_prefix
tool_call_rejection_profiles:
  parser:
    status_before_output: 500
    rules:
      - kind: tool_not_offered
        source: test
        grammar: 'tool ''([a-zA-Z0-9_-]{1,64})'' not found'
`

func TestPatchProviderLabelPreservesEveryLocalProviderField(t *testing.T) {
	configtest.Overlay(t, map[config.Rel]string{config.Providers: configtest.ShipProviders(t, patchRoundtripShipYAML)})
	dir := t.TempDir()
	localPath := filepath.Join(dir, "providers.local.yaml")
	catalog, err := llm.NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "load provider catalog", err)
	registry, err := llm.NewRegistry(t.Context(), catalog, credentialstest.Open(t, filepath.Join(dir, "vault.age")), nil)
	testutil.FailErr(t, "create provider registry", err)
	svc := &llm.Service{Catalog: catalog, Registry: registry}
	t.Cleanup(func() {
		testutil.FailErr(t, "close provider registry", svc.Close(context.WithoutCancel(t.Context())))
	})

	handler := New(svc, projecttest.NewRegistry(t), events.NewMemoryHub(), &httpio.Responder{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	router := chi.NewRouter()
	router.Patch("/v1/providers/{provider_id}", handler.UpdateProvider)

	maxConc := 7
	reqKey := true
	retryOverride := &providerretry.ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   15000,
		BackoffMs:   []int{250, 500},
		Statuses:    []int{429, 503},
		WaitHeaders: []string{"Retry-After"},
	}

	withOverride := llm.ProviderEntry{
		MaxConcurrentRequests:       &maxConc,
		ID:                          "custom-anthropic-override",
		Kind:                        "anthropic",
		Label:                       "Custom Anthropic Override",
		BaseURL:                     "https://override.example.invalid/v1",
		EndpointStyle:               llm.EndpointStyleURL,
		ReasoningWire:               providerprofile.ReasoningWireContent,
		AdaptiveOrchestrationEffort: "high",
		APIKeyEnv:                   "CUSTOM_ANTHROPIC_API_KEY",
		RequiresAPIKey:              &reqKey,
		AmbientAuth:                 "aws-sdk-chain",
		Models:                      []modelinfo.Entry{{ID: "claude-sonnet-4-6"}},
		LocalFree:                   true,
		Platforms:                   []string{"macos", "linux"},
		HTTPRetryOverride:           retryOverride,
		RejectionReasons: []llm.ProviderRejectionRule{
			{Status: 400, CodePath: "error.code", Code: "bad_request", Reason: "invalid_request"},
		},
		PromptCacheProfile:       "anthropic",
		ToolCallRejectionProfile: "parser",
		ModelIDNamespaceOverride: "none",
	}

	withProfile := withOverride
	withProfile.ID = "custom-anthropic-profile"
	withProfile.Label = "Custom Anthropic Profile"
	withProfile.BaseURL = "https://profile.example.invalid/v1"
	withProfile.HTTPRetryOverride = nil
	withProfile.HTTPRetryProfile = "hosted"

	// Ensure the union of the two fixtures populates every YAML-serialized local field
	// except the two trust fields (HTTPRetryProfile and HTTPRetryOverride are mutually exclusive).
	rvOverride := reflect.ValueOf(withOverride)
	rvProfile := reflect.ValueOf(withProfile)
	rt := rvOverride.Type()
	for i := range rt.NumField() {
		f := rt.Field(i)
		tag := f.Tag.Get("yaml")
		if tag == "" || tag == "-" || strings.HasPrefix(tag, "-,") {
			continue
		}
		if f.Name == "SecretScreenTrust" || f.Name == "SecretScreenTrustOperation" {
			continue
		}
		if rvOverride.Field(i).IsZero() && rvProfile.Field(i).IsZero() {
			t.Fatalf("fixtures must set non-default value for YAML field %s", f.Name)
		}
	}

	readStored := func(id string) llm.ProviderEntry {
		t.Helper()
		raw, err := os.ReadFile(localPath)
		testutil.FailErr(t, "read providers.local.yaml", err)
		var cfg llm.ProviderConfig
		testutil.FailErr(t, "unmarshal providers.local.yaml", yaml.Unmarshal(raw, &cfg))
		for _, p := range cfg.Providers {
			if p.ID == id {
				return p
			}
		}
		t.Fatalf("provider %q not found in %s", id, localPath)
		return llm.ProviderEntry{}
	}

	for _, initial := range []llm.ProviderEntry{withOverride, withProfile} {
		testutil.FailErr(t, "put provider "+initial.ID, svc.PutProvider(t.Context(), initial))
		// Bind trust to the resolved destination so trust fields are also preserved on label-only PATCH.
		gotBefore, ok := catalog.Get(initial.ID)
		if !ok {
			t.Fatalf("catalog.Get(%q) missing", initial.ID)
		}
		dest := gotBefore.SecretDestinationID()
		_, err := svc.TrustProviderForSecrets(t.Context(), initial.ID, dest, "op-patch")
		testutil.FailErr(t, "trust provider "+initial.ID, err)

		body := bytes.NewBufferString(`{"label":"Renamed ` + initial.ID + `"}`)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/v1/providers/"+initial.ID, body)
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("PATCH %s status = %d, want 200; body=%s", initial.ID, resp.Code, resp.Body.String())
		}

		got := readStored(initial.ID)
		want := initial
		want.Label = "Renamed " + initial.ID
		want.SecretScreenTrust = dest
		want.SecretScreenTrustOperation = "op-patch"
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("after label-only PATCH (%s):\n got: %+v\nwant: %+v", initial.ID, got, want)
		}
	}
}
