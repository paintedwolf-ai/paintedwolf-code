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

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/models" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"demo-model"}]}`))
	}))
	defer srv.Close()

	// Configured strategy uses discovery.FromProfile.
	configured := providerprofile.Profile{
		Discovery:        providerprofile.DiscoveryConfigured,
		DiscoveryProfile: discovery.OpenAIProfile(),
	}
	entries, err := fetchDiscoveredModels(t.Context(), srv.Client(), configured, srv.URL, "test-key")
	if err != nil {
		t.Fatalf("DiscoveryConfigured error = %v", err)
	}
	if len(entries) != 1 || entries[0].ID != "demo-model" {
		t.Fatalf("DiscoveryConfigured entries = %+v, want [demo-model]", entries)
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

	// Unhandled or removed strategy fails closed instead of falling back to FromProfile.
	if _, err := fetchDiscoveredModels(t.Context(), srv.Client(), providerprofile.Profile{
		Discovery: providerprofile.DiscoveryStrategy("unhandled_strategy"),
	}, srv.URL, "test-key"); err == nil {
		t.Fatal("unhandled strategy expected error, got nil")
	}
	if hits.Load() != 1 {
		t.Fatalf("unhandled strategy fell back to server (hits=%d)", hits.Load())
	}
}
