package llm

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/testutil"
	"gopkg.in/yaml.v3"
)

func TestProviderSecretTrustPreservesEveryLocalProviderField(t *testing.T) {
	shipYAML, err := config.Read(config.Providers)
	testutil.FailErr(t, "read ship providers", err)
	catalog := mustCatalogCloneShipToLocal(t, string(shipYAML))
	creds := credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age"))
	registry, err := fixtureRegistry(t, catalog, creds, nil)
	testutil.FailErr(t, "new registry", err)
	svc := &Service{Catalog: catalog, Registry: registry}

	maxConc := 7
	reqKey := true
	retryOverride := &providerretry.ProviderHTTPRetry{
		MaxRetries: 4,
		MaxWaitMs:  15000,
		BackoffMs:  []int{250, 500},
		Statuses:   []int{429, 503},
	}
	want := ProviderEntry{
		MaxConcurrentRequests:       &maxConc,
		ID:                          "custom-anthropic",
		Kind:                        "anthropic",
		Label:                       "Custom Anthropic",
		BaseURL:                     "https://example.invalid/v1",
		EndpointStyle:               EndpointStyleURL,
		ReasoningWire:               providerprofile.ReasoningWireContent,
		AdaptiveOrchestrationEffort: "high",
		APIKeyEnv:                   "CUSTOM_ANTHROPIC_API_KEY",
		RequiresAPIKey:              &reqKey,
		AmbientAuth:                 "none",
		Models:                      []modelinfo.Entry{{ID: "claude-sonnet-4-6"}},
		LocalFree:                   true,
		Platforms:                   []string{"darwin", "linux"},
		HTTPRetryProfile:            "hosted-standard",
		HTTPRetryOverride:           retryOverride,
		RejectionReasons: []ProviderRejectionRule{
			{Status: 400, Code: "bad_request", Reason: "invalid_request"},
		},
		PromptCacheProfile:       "anthropic",
		ToolCallRejectionProfile: "ollama",
		ModelIDNamespaceOverride: "none",
	}

	// Ensure the test fixture populates every YAML-serialized local field except the two trust fields.
	rv := reflect.ValueOf(want)
	rt := rv.Type()
	for i := range rt.NumField() {
		f := rt.Field(i)
		tag := f.Tag.Get("yaml")
		if tag == "" || tag == "-" || strings.HasPrefix(tag, "-,") {
			continue
		}
		if f.Name == "SecretScreenTrust" || f.Name == "SecretScreenTrustOperation" {
			continue
		}
		if rv.Field(i).IsZero() {
			t.Fatalf("fixture must set non-default value for YAML field %s", f.Name)
		}
	}

	testutil.FailErr(t, "put provider", svc.PutProvider(t.Context(), want))

	// Mutating MaxConcurrentRequests returned by Catalog.Get must not alias catalog state.
	gotBefore, ok := catalog.Get(want.ID)
	if !ok || gotBefore.MaxConcurrentRequests == nil {
		t.Fatalf("catalog.Get(%q) = %+v, %v", want.ID, gotBefore, ok)
	}
	*gotBefore.MaxConcurrentRequests = 999
	gotCheck, _ := catalog.Get(want.ID)
	if gotCheck.MaxConcurrentRequests == nil || *gotCheck.MaxConcurrentRequests != 7 {
		t.Fatalf("catalog MaxConcurrentRequests aliased: got %v, want 7", gotCheck.MaxConcurrentRequests)
	}

	dest := gotCheck.SecretDestinationID()
	changed, err := svc.TrustProviderForSecrets(t.Context(), want.ID, dest, "op-1")
	testutil.FailErr(t, "trust provider", err)
	if !changed {
		t.Fatal("expected trust to change provider state")
	}

	readStored := func() ProviderEntry {
		t.Helper()
		raw, err := os.ReadFile(catalog.localPath)
		testutil.FailErr(t, "read providers.local.yaml", err)
		var cfg ProviderConfig
		testutil.FailErr(t, "unmarshal providers.local.yaml", yaml.Unmarshal(raw, &cfg))
		for _, p := range cfg.Providers {
			if p.ID == want.ID {
				return p
			}
		}
		t.Fatalf("provider %q not found in %s", want.ID, catalog.localPath)
		return ProviderEntry{}
	}

	trusted := readStored()
	wantTrusted := want
	wantTrusted.SecretScreenTrust = dest
	wantTrusted.SecretScreenTrustOperation = "op-1"
	if !reflect.DeepEqual(trusted, wantTrusted) {
		t.Fatalf("after trust:\n got: %+v\nwant: %+v", trusted, wantTrusted)
	}

	changed, err = svc.WithdrawProviderSecretTrust(t.Context(), want.ID, dest, "op-1")
	testutil.FailErr(t, "withdraw trust", err)
	if !changed {
		t.Fatal("expected withdraw to change provider state")
	}

	withdrawn := readStored()
	if !reflect.DeepEqual(withdrawn, want) {
		t.Fatalf("after withdraw:\n got: %+v\nwant: %+v", withdrawn, want)
	}
}
