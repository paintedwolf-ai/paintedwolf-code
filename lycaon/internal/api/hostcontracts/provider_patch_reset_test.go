package hostcontracts

import (
	"strings"
	"testing"

	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestProviderPatchNullRestoresDefaultsAndOmissionPreservesValues(t *testing.T) {
	discovery := contractfixture.NewProvADiscoveryServer(t)
	ship := strings.Replace(contractfixture.FakeProvidersYAML(discovery.URL), `api_key_env: ""`, `api_key_env: TEMPLATE_KEY`, 1)
	server, base := contractfixture.NewProviderTestServerWithCatalogs(t, ship, ship)
	contractfixture.CreateProviderJSON(t, base, `{"id":"custom-instance","kind":"prov-a","label":"Custom","base_url":"https://proxy.example/v1","api_key_env":"CUSTOM_KEY","requires_api_key":false,"secret_screen_trusted":true,"models":[{"id":"custom-model"}]}`)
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

func TestProviderConcurrencyRoundTrip(t *testing.T) {
	discovery := contractfixture.NewProvADiscoveryServer(t)
	ship := contractfixture.FakeProvidersYAML(discovery.URL)
	_, base := contractfixture.NewProviderTestServerWithCatalogs(t, ship, ship)
	got := contractfixture.CreateProviderJSON(t, base, `{"id":"concurrent-route","kind":"prov-a","max_concurrent_requests":3}`)
	if got.MaxConcurrentRequests == nil || *got.MaxConcurrentRequests != 3 {
		t.Fatalf("create: %+v", got.MaxConcurrentRequests)
	}
	got = contractfixture.PutProviderJSON(t, base, "concurrent-route", `{"label":"Renamed"}`)
	if got.MaxConcurrentRequests == nil || *got.MaxConcurrentRequests != 3 {
		t.Fatal("partial update dropped concurrency")
	}
	got = contractfixture.PutProviderJSON(t, base, "concurrent-route", `{"max_concurrent_requests":null}`)
	if got.MaxConcurrentRequests != nil {
		t.Fatal("explicit reset did not restore default")
	}
}
