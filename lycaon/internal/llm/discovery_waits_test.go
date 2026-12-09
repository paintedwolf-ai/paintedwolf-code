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
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Rebuilding the registry and listing providers serve a stale listing without
// waiting on its refresh; one detached refresh replaces it.
func TestProviderWritesAndListingsDoNotWaitOnStaleListings(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/v1/models" {
			http.NotFound(w, req)
			return
		}
		calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"data": []map[string]string{{"id": "listed"}}})
	}))
	t.Cleanup(server.Close)
	yaml := "providers:\n  - id: local\n    kind: openai-compatible\n    base_url: " + server.URL + "/v1\n    api_key_env: \"\"\n    models: []\n" + MinimalShipHTTPRetryYAML
	catalog := mustCatalogCloneShipToLocal(t, yaml)
	reg, err := fixtureRegistry(t, catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	testutil.FailErr(t, "build registry", err)
	entry, _ := catalog.Get("local")
	key := discoveryCacheKey(entry.ID, providerprofile.OpenAI(), entry.BaseURL, "")
	cached, fresh, cacheErr := reg.discovery.Get(key)
	testutil.FailErr(t, "read initial listing", cacheErr)
	if !fresh || calls.Load() != 1 {
		t.Fatalf("initial listing fresh=%v after %d fetches", fresh, calls.Load())
	}
	testutil.FailErr(t, "close initial discovery", reg.discovery.Close(t.Context()))
	now := time.Now()
	reg.discovery = discovery.NewCache(func() time.Time { return now }, lastingDiscovery)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", reg.discovery.Close(context.Background())) })
	reg.discovery.Put(key, cached, nil)
	now = now.Add(2 * discovery.CacheTTL)

	ctx := workcount.Operation(t.Context(), "stale-listing-test")
	waits := workcount.For("blocking_waits")
	waitKey := "stale-listing-test." + string(workcount.WaitDiscoveryFetch)
	testutil.FailErr(t, "rebuild", reg.rebuild(ctx))
	listed := reg.List(ctx)
	if got := waits.Count(waitKey); got != 0 {
		t.Fatalf("a rebuild and a listing waited %d times on a stale listing", got)
	}
	if len(listed) == 0 || len(listed[0].Models) == 0 {
		t.Fatalf("listing dropped the stale models: %+v", listed)
	}
	// The refresh is in flight or done: joining it reads its result.
	if _, err := reg.discovery.Load(t.Context(), key, nil); err != nil {
		t.Fatalf("join the refresh: %v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("stale listing refreshed by %d fetches, want one", got-1)
	}
}

func TestOnlyTheHostRuntimeListingLasts(t *testing.T) {
	if !lastingDiscovery(discoveryCacheKey(IncludedProviderID, providerprofile.Profile{Discovery: providerprofile.DiscoveryNativeGeneration}, "", "")) {
		t.Fatal("the host runtime listing expires")
	}
	if lastingDiscovery(discoveryCacheKey("remote", providerprofile.OpenAI(), "https://example.invalid/v1", "key")) {
		t.Fatal("a remote listing lasts")
	}
}
