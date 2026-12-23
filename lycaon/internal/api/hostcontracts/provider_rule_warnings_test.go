package hostcontracts

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestDeviceModelRuleWarningVisibility(t *testing.T) {
	server := contractfixture.NewProvADiscoveryServer(t)
	shipped := contractfixture.FakeProvidersYAML(server.URL)
	const private = "private-model-pattern"
	_, base := contractfixture.NewProviderTestServerWithCatalogs(t, shipped, shipped+"\nmodel_thinking:\n  - match: ["+private+"]\n    style: none\n")
	for _, path := range []string{"/v1/providers", "/v1/model-rule-warnings"} {
		for _, authenticated := range []bool{false, true} {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+path, nil)
			testutil.FailErr(t, "prepare device settings read", err)
			if authenticated {
				req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
			}
			response, err := http.DefaultClient.Do(req)
			testutil.FailErr(t, "read device settings", err)
			body, err := io.ReadAll(response.Body)
			testutil.FailErr(t, "read response", err)
			testutil.FailErr(t, "close response", response.Body.Close())
			exposure.Absent(t, string(body), private)
			if !authenticated {
				if response.StatusCode != http.StatusUnauthorized {
					t.Fatalf("unauthenticated %s status %d", path, response.StatusCode)
				}
				exposure.Absent(t, string(body), string(wire.ModelRuleWarningReasonUnsupportedSubstring))
				continue
			}
			if response.StatusCode != http.StatusOK {
				t.Fatalf("%s status %d", path, response.StatusCode)
			}
			if path == "/v1/providers" {
				var listed wire.ProviderListResponse
				testutil.FailErr(t, "decode provider listing", json.Unmarshal(body, &listed))
				if len(listed.Providers) == 0 {
					t.Fatal("provider listing is empty")
				}
				continue
			}
			var warnings wire.ModelRuleWarningListResponse
			testutil.FailErr(t, "decode rule warnings", json.Unmarshal(body, &warnings))
			want := wire.ModelRuleWarning{Table: wire.ModelRuleTableModelThinking, Index: 0, Reason: wire.ModelRuleWarningReasonUnsupportedSubstring}
			if len(warnings.ModelRuleWarnings) != 1 || warnings.ModelRuleWarnings[0] != want {
				t.Fatalf("rule warnings %v", warnings.ModelRuleWarnings)
			}
		}
	}
}
