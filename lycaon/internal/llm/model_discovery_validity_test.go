package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A prompt's metadata read after session preparation must not refetch a
// catalog that nothing has changed since discovery.
func TestModelMetadataReadDoesNotRefetchValidCatalog(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/models" {
			http.NotFound(w, req)
			return
		}
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "known"}}})
	}))
	t.Cleanup(server.Close)
	yaml := "providers:\n  - id: local\n    kind: openai-compatible\n    base_url: " + server.URL + "/v1\n    api_key_env: \"\"\n    models:\n      - id: known\n" + MinimalShipHTTPRetryYAML
	catalog := mustCatalogCloneShipToLocal(t, yaml)
	reg, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		reg.SetOutboundSecretScreen(NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "build registry", err)
	testutil.FailErr(t, "close initial discovery", reg.discovery.Close(t.Context()))
	now := time.Unix(1_700_000_000, 0)
	reg.discovery = discovery.NewCache(func() time.Time { return now })
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", reg.discovery.Close(context.Background())) })

	base := calls.Load()
	_ = reg.EffectiveModels(t.Context(), "local")
	if got := calls.Load() - base; got != 1 {
		t.Fatalf("fetches after provider discovery = %d, want 1", got)
	}
	now = now.Add(time.Hour)
	_, refresh := reg.modelSnapshot(t.Context(), "local")
	refresh()
	// Joins any refresh the read started, so the count below is settled.
	_ = reg.EffectiveModels(t.Context(), "local")
	if got := calls.Load() - base; got != 1 {
		t.Fatalf("fetches after metadata read = %d, want 1", got)
	}
	testutil.FailErr(t, "refresh models", reg.RefreshModels(t.Context(), "local"))
	if got := calls.Load() - base; got != 2 {
		t.Fatalf("fetches after explicit refresh = %d, want 2", got)
	}
	testutil.FailErr(t, "provider change", reg.ReloadProviderMutation(t.Context(), "local"))
	_ = reg.EffectiveModels(t.Context(), "local")
	if got := calls.Load() - base; got != 3 {
		t.Fatalf("fetches after provider change = %d, want 3", got)
	}
}
