package llm

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
)

func TestFetchDiscoveredModelsDispatchContracts(t *testing.T) {
	t.Parallel()

	const customListPath = "/v2/custom-catalog"

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != customListPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"custom-configured-model"}]}`))
	}))
	defer srv.Close()

	// Configured strategy dispatches through profile.DiscoveryProfile (distinctive
	// non-default ListPath and response so ignoring DiscoveryProfile fails).
	customProfile := discovery.OpenAIProfile()
	customProfile.ListPath = customListPath
	configured := providerprofile.Profile{
		Discovery:        providerprofile.DiscoveryConfigured,
		DiscoveryProfile: customProfile,
	}
	entries, err := fetchDiscoveredModels(t.Context(), srv.Client(), configured, srv.URL, "test-key")
	if err != nil {
		t.Fatalf("DiscoveryConfigured error = %v", err)
	}
	if len(entries) != 1 || entries[0].ID != "custom-configured-model" {
		t.Fatalf("DiscoveryConfigured entries = %+v, want [custom-configured-model]", entries)
	}
	if hits.Load() != 1 {
		t.Fatalf("DiscoveryConfigured server hits = %d, want 1", hits.Load())
	}

	// DiscoveryNone opts out without network calls.
	noneEntries, err := fetchDiscoveredModels(t.Context(), srv.Client(), providerprofile.Profile{
		Discovery: providerprofile.DiscoveryNone,
	}, srv.URL, "test-key")
	if err != nil || len(noneEntries) != 0 {
		t.Fatalf("DiscoveryNone = (%+v, %v), want (nil, nil)", noneEntries, err)
	}
	if hits.Load() != 1 {
		t.Fatalf("DiscoveryNone unexpectedly contacted server (hits=%d)", hits.Load())
	}

	// DiscoveryNativeGeneration fails closed without network calls.
	if _, err := fetchDiscoveredModels(t.Context(), srv.Client(), providerprofile.Profile{
		Discovery: providerprofile.DiscoveryNativeGeneration,
	}, srv.URL, "test-key"); err == nil {
		t.Fatal("DiscoveryNativeGeneration expected error, got nil")
	}
	if hits.Load() != 1 {
		t.Fatalf("DiscoveryNativeGeneration unexpectedly contacted server (hits=%d)", hits.Load())
	}

	// Unhandled strategy fails closed without contacting the network.
	if _, err := fetchDiscoveredModels(t.Context(), srv.Client(), providerprofile.Profile{
		Discovery:        providerprofile.DiscoveryStrategy("unhandled_strategy"),
		DiscoveryProfile: customProfile,
	}, srv.URL, "test-key"); err == nil {
		t.Fatal("unhandled strategy expected error, got nil")
	}
	if hits.Load() != 1 {
		t.Fatalf("unhandled strategy unexpectedly contacted server (hits=%d)", hits.Load())
	}

	// Zero strategy also fails closed without contacting the network; supported
	// profiles constructed via providerprofile set Discovery explicitly (defaulting
	// to DiscoveryConfigured).
	if _, err := fetchDiscoveredModels(t.Context(), srv.Client(), providerprofile.Profile{
		DiscoveryProfile: customProfile,
	}, srv.URL, "test-key"); err == nil {
		t.Fatal("zero discovery strategy expected error, got nil")
	}
	if hits.Load() != 1 {
		t.Fatalf("zero discovery strategy unexpectedly contacted server (hits=%d)", hits.Load())
	}
}
