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
	for _, authenticated := range []bool{false, true} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/v1/providers", nil)
		testutil.FailErr(t, "prepare provider listing", err)
		if authenticated {
			req.Header.Set("Authorization", "Bearer "+hostapi.TestAPIToken)
		}
		response, err := http.DefaultClient.Do(req)
		testutil.FailErr(t, "read provider listing", err)
		body, err := io.ReadAll(response.Body)
		testutil.FailErr(t, "read response", err)
		testutil.FailErr(t, "close response", response.Body.Close())
		exposure.Absent(t, string(body), private)
		if !authenticated {
			if response.StatusCode != http.StatusUnauthorized {
				t.Fatalf("unauthenticated listing status %d", response.StatusCode)
			}
			exposure.Absent(t, string(body), string(wire.ModelRuleWarningReasonUnsupportedSubstring))
			continue
		}
		var listed wire.ProviderListResponse
		testutil.FailErr(t, "decode provider listing", json.Unmarshal(body, &listed))
		want := wire.ModelRuleWarning{Table: wire.ModelRuleTableModelThinking, Index: 0, Reason: wire.ModelRuleWarningReasonUnsupportedSubstring}
		if response.StatusCode != http.StatusOK || len(listed.Providers) == 0 || len(listed.ModelRuleWarnings) != 1 || listed.ModelRuleWarnings[0] != want {
			t.Fatalf("listing status %d providers %d warnings %v", response.StatusCode, len(listed.Providers), listed.ModelRuleWarnings)
		}
	}
}
