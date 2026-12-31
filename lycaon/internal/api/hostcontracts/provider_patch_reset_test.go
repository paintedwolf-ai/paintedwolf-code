package hostcontracts

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProviderPatchNullRestoresDefaultsAndOmissionPreservesValues(t *testing.T) {
	discovery := contractfixture.NewProvADiscoveryServer(t)
	ship := strings.Replace(contractfixture.FakeProvidersYAML(discovery.URL), `api_key_env: ""`, `api_key_env: TEMPLATE_KEY`, 1)
	server, base := contractfixture.NewProviderTestServerWithCatalogs(t, ship, ship)
	contractfixture.CreateProviderJSON(t, base, `{"id":"custom-instance","kind":"openai-compatible","label":"Custom","base_url":"https://proxy.example/v1","api_key_env":"CUSTOM_KEY","requires_api_key":false,"secret_screen_trusted":true,"models":[{"id":"custom-model"}]}`)
	cases := []struct {
		field string
		check func(t *testing.T)
	}{
		{"label", func(t *testing.T) {
			got, _ := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if got.Label != "custom-instance" {
				t.Fatalf("default label=%q", got.Label)
			}
		}},
		{"api_key_env", func(t *testing.T) {
			got, _ := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if got.APIKeyEnv != "TEMPLATE_KEY" {
				t.Fatalf("default key hint=%q", got.APIKeyEnv)
			}
		}},
		{"requires_api_key", func(t *testing.T) {
			got, _ := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if !got.RequiresAPIKey || got.RequiresAPIKeyOverride {
				t.Fatal("kind authentication requirement was not restored")
			}
		}},
		{"secret_screen_trusted", func(t *testing.T) {
			got, _ := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if got.SecretScreenTrust != "" {
				t.Fatal("trust default must require a human decision")
			}
		}},
		{"models", func(t *testing.T) {
			got, _ := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if len(got.Models) != 0 {
				t.Fatalf("configured models=%+v", got.Models)
			}
		}},
		{"base_url", func(t *testing.T) {
			got, _ := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if got.BaseURL != discovery.URL {
				t.Fatalf("default endpoint=%q, want %q", got.BaseURL, discovery.URL)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.field, func(t *testing.T) {
			contractfixture.PutProviderJSON(t, base, "custom-instance", `{"`+tc.field+`":null}`)
			tc.check(t)
			before, ok := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if !ok {
				t.Fatal("provider missing")
			}
			contractfixture.PutProviderJSON(t, base, "custom-instance", `{}`)
			after, ok := server.Admin.Project.Verification.LLMService.Catalog.Get("custom-instance")
			if !ok {
				t.Fatal("provider missing after empty patch")
			}
			// The resolved state survives catalog reload as well as the HTTP projection.
			testutil.FailErr(t, "reload provider catalog", server.Admin.Project.Verification.LLMService.Catalog.Reload())
			tc.check(t)
			if before.Label != after.Label || before.BaseURL != after.BaseURL || before.APIKeyEnv != after.APIKeyEnv || before.RequiresAPIKey != after.RequiresAPIKey || before.SecretScreenTrust != after.SecretScreenTrust || len(before.Models) != len(after.Models) {
				t.Fatalf("empty patch changed provider: before=%+v after=%+v", before, after)
			}
		})
	}
}

// A refused edit names the field and leaves the stored provider usable as it was.
func TestProviderPatchRefusalKeepsTheStoredProvider(t *testing.T) {
	discovery := contractfixture.NewProvADiscoveryServer(t)
	ship := contractfixture.FakeProvidersYAML(discovery.URL)
	server, base := contractfixture.NewProviderTestServerWithCatalogs(t, ship, ship)
	contractfixture.CreateProviderJSON(t, base, `{"id":"own-route","kind":"openai-compatible","label":"Own","base_url":"https://proxy.example/v1","models":[{"id":"own-model"}]}`)
	for _, tc := range []struct {
		name, provider, body, field string
		status                      int
		code                        wire.ApiErrorCode
	}{
		{"address without a scheme", "own-route", `{"label":"New","base_url":"proxy.example/v1"}`, "base_url", http.StatusBadRequest, wire.ApiErrorCodeInvalidRequest},
		{"blank name", "own-route", `{"label":"  ","base_url":"https://other.example/v1"}`, "label", http.StatusBadRequest, wire.ApiErrorCodeInvalidRequest},
		{"model without an id", "own-route", `{"label":"New","models":[{"id":"other-model"},{"id":" "}]}`, "models", http.StatusBadRequest, wire.ApiErrorCodeInvalidRequest},
		{"unknown provider", "missing", `{"label":"New"}`, "", http.StatusNotFound, wire.ApiErrorCodeProviderNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, base+"/v1/providers/"+tc.provider, strings.NewReader(tc.body))
			testutil.FailErr(t, "build provider update", err)
			req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			testutil.FailErr(t, "submit provider update", err)
			defer resp.Body.Close()
			var refused wire.ErrorResponse
			testutil.FailErr(t, "decode refusal", json.NewDecoder(resp.Body).Decode(&refused))
			field, _ := refused.Details["field"].(string)
			if resp.StatusCode != tc.status || refused.Code != tc.code || field != tc.field {
				t.Fatalf("refusal = %d %+v, want %d %s for %q", resp.StatusCode, refused, tc.status, tc.code, tc.field)
			}
			catalog := server.Admin.Project.Verification.LLMService.Catalog
			testutil.FailErr(t, "reload provider catalog", catalog.Reload())
			stored, ok := catalog.Get("own-route")
			if !ok || stored.Label != "Own" || stored.BaseURL != "https://proxy.example/v1" || len(stored.Models) != 1 || stored.Models[0].ID != "own-model" {
				t.Fatalf("refused update changed the stored provider: %+v", stored)
			}
			if _, created := catalog.Get("missing"); created {
				t.Fatal("update of an unknown provider created it")
			}
		})
	}
}

func TestProviderConcurrencyRoundTrip(t *testing.T) {
	discovery := contractfixture.NewProvADiscoveryServer(t)
	ship := contractfixture.FakeProvidersYAML(discovery.URL)
	server, base := contractfixture.NewProviderTestServerWithCatalogs(t, ship, ship)
	got := contractfixture.CreateProviderJSON(t, base, `{"id":"concurrent-route","kind":"openai-compatible","max_concurrent_requests":3}`)
	if got.MaxConcurrentRequests == nil || *got.MaxConcurrentRequests != 3 {
		t.Fatalf("create: %+v", got.MaxConcurrentRequests)
	}
	got = contractfixture.PutProviderJSON(t, base, "concurrent-route", `{"label":"Renamed"}`)
	if got.MaxConcurrentRequests == nil || *got.MaxConcurrentRequests != 3 {
		t.Fatal("partial update dropped concurrency")
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, base+"/v1/providers/concurrent-route",
		strings.NewReader(`{"label":"Must not persist","max_concurrent_requests":0}`))
	testutil.FailErr(t, "build invalid concurrency update", err)
	req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	testutil.FailErr(t, "submit invalid concurrency update", err)
	defer resp.Body.Close()
	var rejected wire.ErrorResponse
	testutil.FailErr(t, "decode invalid concurrency response", json.NewDecoder(resp.Body).Decode(&rejected))
	if resp.StatusCode != http.StatusBadRequest || rejected.Code != wire.ApiErrorCodeInvalidRequest ||
		rejected.Details["field"] != "max_concurrent_requests" || rejected.Details["reason"] != "must be positive" {
		t.Fatalf("invalid concurrency response = %d %+v", resp.StatusCode, rejected)
	}
	catalog := server.Admin.Project.Verification.LLMService.Catalog
	testutil.FailErr(t, "reload provider catalog after rejection", catalog.Reload())
	stored, ok := catalog.Get("concurrent-route")
	if !ok || stored.Label != "Renamed" || stored.MaxConcurrentRequests == nil || *stored.MaxConcurrentRequests != 3 {
		t.Fatal("invalid concurrency update changed the stored provider")
	}
	got = contractfixture.PutProviderJSON(t, base, "concurrent-route", `{"max_concurrent_requests":null}`)
	if got.MaxConcurrentRequests != nil {
		t.Fatal("explicit reset did not restore default")
	}
}

func TestLoadLocalGenerationReportsUnavailableRuntime(t *testing.T) {
	_, base := contractfixture.NewProviderTestServer(t)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		base+"/v1/providers/"+llm.IncludedProviderID+"/local-model/load", nil)
	testutil.FailErr(t, "build local model load request", err)
	req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
	resp, err := http.DefaultClient.Do(req)
	testutil.FailErr(t, "load local model", err)
	defer resp.Body.Close()
	var failure wire.ErrorResponse
	testutil.FailErr(t, "decode local model load response", json.NewDecoder(resp.Body).Decode(&failure))
	if resp.StatusCode != http.StatusBadRequest || failure.Code != wire.ApiErrorCodeInvalidRequest ||
		strings.TrimSpace(failure.Message) == "" {
		t.Fatalf("load without a native runtime = %d %+v", resp.StatusCode, failure)
	}
}
