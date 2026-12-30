package llm

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

const trustRoundtripShipYAML = `providers:
  - id: anthropic
    kind: anthropic
    label: Anthropic
    base_url: https://api.anthropic.com
    endpoint_style: url
    api_key_env: ANTHROPIC_API_KEY
    ambient_auth: aws-sdk-chain
    local_free: true
    platforms: [darwin, linux]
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

func TestProviderSecretTrustPreservesEveryLocalProviderField(t *testing.T) {
	stageShipProviders(t, trustRoundtripShipYAML)
	localPath := filepath.Join(t.TempDir(), "providers.local.yaml")
	catalog, err := NewProviderCatalogAt(localPath)
	testutil.FailErr(t, "new catalog", err)

	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	testutil.FailErr(t, "new registry", err)
	svc := &Service{Catalog: catalog, Registry: registry}

	maxConc := 7
	reqKey := true
	retryOverride := &providerretry.ProviderHTTPRetry{
		MaxRetries:  2,
		MaxWaitMs:   15000,
		BackoffMs:   []int{250, 500},
		Statuses:    []int{429, 503},
		WaitHeaders: []string{"Retry-After"},
	}

	withOverride := ProviderEntry{
		MaxConcurrentRequests:       &maxConc,
		ID:                          "custom-anthropic-override",
		Kind:                        "anthropic",
		Label:                       "Custom Anthropic Override",
		BaseURL:                     "https://override.example.invalid/v1",
		EndpointStyle:               EndpointStyleURL,
		ReasoningWire:               providerprofile.ReasoningWireContent,
		AdaptiveOrchestrationEffort: "high",
		APIKeyEnv:                   "CUSTOM_ANTHROPIC_API_KEY",
		RequiresAPIKey:              &reqKey,
		AmbientAuth:                 "aws-sdk-chain",
		Models:                      []modelinfo.Entry{{ID: "claude-sonnet-4-6"}},
		LocalFree:                   true,
		Platforms:                   []string{"darwin", "linux"},
		HTTPRetryOverride:           retryOverride,
		RejectionReasons: []ProviderRejectionRule{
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

	readStored := func(id string) ProviderEntry {
		t.Helper()
		raw, err := os.ReadFile(catalog.localPath)
		testutil.FailErr(t, "read providers.local.yaml", err)
		var cfg ProviderConfig
		testutil.FailErr(t, "unmarshal providers.local.yaml", yaml.Unmarshal(raw, &cfg))
		for _, p := range cfg.Providers {
			if p.ID == id {
				return p
			}
		}
		t.Fatalf("provider %q not found in %s", id, catalog.localPath)
		return ProviderEntry{}
	}

	for _, want := range []ProviderEntry{withOverride, withProfile} {
		testutil.FailErr(t, "put provider "+want.ID, svc.PutProvider(t.Context(), want))

		// Mutating MaxConcurrentRequests returned by Catalog.Get must not alias catalog state.
		gotBefore, ok := catalog.Get(want.ID)
		if !ok || gotBefore.MaxConcurrentRequests == nil {
			t.Fatalf("catalog.Get(%q) = %+v, %v", want.ID, gotBefore, ok)
		}
		*gotBefore.MaxConcurrentRequests = 999
		gotCheck, _ := catalog.Get(want.ID)
		if gotCheck.MaxConcurrentRequests == nil || *gotCheck.MaxConcurrentRequests != 7 {
			t.Fatalf("catalog MaxConcurrentRequests aliased for %q: got %v, want 7", want.ID, gotCheck.MaxConcurrentRequests)
		}

		dest := gotCheck.SecretDestinationID()
		changed, err := svc.TrustProviderForSecrets(t.Context(), want.ID, dest, "op-1")
		testutil.FailErr(t, "trust provider "+want.ID, err)
		if !changed {
			t.Fatalf("expected trust to change provider state for %q", want.ID)
		}

		trusted := readStored(want.ID)
		wantTrusted := want
		wantTrusted.SecretScreenTrust = dest
		wantTrusted.SecretScreenTrustOperation = "op-1"
		if !reflect.DeepEqual(trusted, wantTrusted) {
			t.Fatalf("after trust (%s):\n got: %+v\nwant: %+v", want.ID, trusted, wantTrusted)
		}

		changed, err = svc.WithdrawProviderSecretTrust(t.Context(), want.ID, dest, "op-1")
		testutil.FailErr(t, "withdraw trust "+want.ID, err)
		if !changed {
			t.Fatalf("expected withdraw to change provider state for %q", want.ID)
		}

		withdrawn := readStored(want.ID)
		if !reflect.DeepEqual(withdrawn, want) {
			t.Fatalf("after withdraw (%s):\n got: %+v\nwant: %+v", want.ID, withdrawn, want)
		}
	}
}
