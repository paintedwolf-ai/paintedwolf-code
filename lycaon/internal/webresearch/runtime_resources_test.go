package webresearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestRuntimeProviderCachesStayLocal(t *testing.T) {
	cat := testCatalog(t)
	left, right := NewRegistry(cat, nil), NewRegistry(cat, nil)
	settings := Settings{}
	for _, reg := range []*Registry{left, right} {
		reg.storeProviderSeed("brave", "query", 5, settings, providerOutcome{ok: true, hits: []WebHit{{URL: "https://example.com/hit"}}})
		reg.storeWholeSearch("query", Period{}, 5, settings, "brave", WebSearchResult{OK: true, Results: []WebHit{{URL: "https://example.com/hit"}}})
	}
	Runtime{Registry: left}.InvalidateProvider("brave")
	if _, ok := left.cachedProviderSeed("brave", "query", 5, settings); ok {
		t.Fatal("invalidated runtime retained provider seed")
	}
	if _, ok := left.cachedWholeSearch("query", Period{}, 5, settings, "brave"); ok {
		t.Fatal("invalidated runtime retained search result")
	}
	if _, ok := right.cachedProviderSeed("brave", "query", 5, settings); !ok {
		t.Fatal("provider repair invalidated another runtime")
	}
	if _, ok := right.cachedWholeSearch("query", Period{}, 5, settings, "brave"); !ok {
		t.Fatal("provider repair invalidated another runtime's result")
	}
	fresh := NewRegistry(cat, nil)
	if _, ok := fresh.cachedProviderSeed("brave", "query", 5, settings); ok {
		t.Fatal("new runtime inherited provider seed")
	}
	if _, ok := fresh.cachedWholeSearch("query", Period{}, 5, settings, "brave"); ok {
		t.Fatal("new runtime inherited search result")
	}
}

func TestRuntimeFetchBudgetsStayLocal(t *testing.T) {
	limits := FetchURLLimits{SessionMaxFetches: 1, SessionWindow: time.Hour, HostMaxInFlight: 1}
	left, right := Runtime{FetchBudget: NewFetchBudget(limits)}, Runtime{FetchBudget: NewFetchBudget(limits)}
	release, err := left.FetchBudget.Acquire(context.Background(), "session", "https://example.com")
	testutil.FailErr(t, "reserve left runtime", err)
	defer release()
	otherRelease, err := right.FetchBudget.Acquire(context.Background(), "session", "https://example.com")
	testutil.FailErr(t, "reserve right runtime", err)
	otherRelease()
	if _, err := left.FetchBudget.Acquire(context.Background(), "session", "https://example.com"); err == nil {
		t.Fatal("new runtime reset another runtime's session cap")
	}
}

func TestDiscoveryAdmissionUsesExactReservation(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())
	discovery.slots = make(chan struct{}, 1)
	release, ok := discovery.tryAcquire()
	if !ok {
		t.Fatal("first reservation rejected")
	}
	if _, ok := discovery.tryAcquire(); ok {
		t.Fatal("admitted above capacity")
	}
	independent := NewDiscovery(newTestCrawler())
	other, ok := independent.tryAcquire()
	if !ok {
		t.Fatal("another runtime consumed independent capacity")
	}
	other()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := discovery.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquire = %v", err)
	}
	release()
	next, ok := discovery.tryAcquire()
	if !ok {
		t.Fatal("released capacity unavailable")
	}
	release()
	if _, ok := discovery.tryAcquire(); ok {
		t.Fatal("duplicate release consumed a later reservation")
	}
	next()
}

func TestDiscoveryMemoryStaysLocal(t *testing.T) {
	left, right := NewDiscovery(newTestCrawler()), NewDiscovery(newTestCrawler())
	left.recordSeen("session", []WebHit{{URL: "https://example.com/hit"}})
	if len(left.seenURLs("session")) != 1 {
		t.Fatal("recorded hit missing")
	}
	if len(right.seenURLs("session")) != 0 {
		t.Fatal("independent runtime inherited session memory")
	}
	left.storeSeedPlan("query", Period{}, "task", seedPlan{})
	if _, ok := left.cachedSeedPlan("query", Period{}, "task"); !ok {
		t.Fatal("stored plan missing")
	}
	if _, ok := right.cachedSeedPlan("query", Period{}, "task"); ok {
		t.Fatal("independent runtime inherited seed plan")
	}
}

func TestDiscoverySeedAdmissionUsesExactReservation(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())
	releases := make([]func(), seedCallMaxParallelShared)
	for i := range releases {
		release, err := discovery.acquireSeed(t.Context(), "provider", true)
		testutil.FailErr(t, "reserve seed call", err)
		releases[i] = release
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := discovery.acquireSeed(ctx, "provider", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled seed acquire = %v", err)
	}
	independent := NewDiscovery(newTestCrawler())
	other, err := independent.acquireSeed(t.Context(), "provider", true)
	testutil.FailErr(t, "reserve independent seed call", err)
	other()
	releases[0]()
	next, err := discovery.acquireSeed(t.Context(), "provider", true)
	testutil.FailErr(t, "reserve released seed call", err)
	releases[0]()
	if _, err := discovery.acquireSeed(ctx, "provider", true); !errors.Is(err, context.Canceled) {
		t.Fatalf("duplicate release freed a later seed call: %v", err)
	}
	next()
	for _, release := range releases {
		release()
	}
}

func TestCrawlerStateStaysLocal(t *testing.T) {
	left, right := NewCrawler(nil), NewCrawler(nil)
	left.politeRecord("busy.example", 429, "30")
	if _, err := left.politeAcquire(t.Context(), "busy.example", turnForPage); !errors.Is(err, errHostCoolingDown) {
		t.Fatalf("rate limited crawler = %v", err)
	}
	release, err := right.politeAcquire(t.Context(), "busy.example", turnForPage)
	testutil.FailErr(t, "independent host admission", err)
	release()
	release()
	left.storeRobotsBody("busy.example", "User-agent: *\nDisallow: /private")
	if _, ok := right.cachedRobotsBody("busy.example"); ok {
		t.Fatal("another crawler inherited robots state")
	}
	if body, ok := left.cachedRobotsBody("busy.example"); !ok || body == "" {
		t.Fatal("stored robots body missing")
	}
	left.indexes.put("https://busy.example", siteIndexBase{staticLinks: []indexCandidate{{URL: "https://busy.example/page"}}})
	if _, ok := right.indexes.get("https://busy.example"); ok {
		t.Fatal("another crawler inherited site index")
	}
}

func TestCrawlerRetainsActiveHostGateAcrossEviction(t *testing.T) {
	crawler := NewCrawler(nil)
	release, err := crawler.politeAcquire(t.Context(), "active.example", turnForPage)
	testutil.FailErr(t, "reserve active host", err)
	defer release()
	gate := crawler.gateFor("active.example")
	for i := 0; i < politeMaxHosts+1; i++ {
		crawler.gateFor(fmt.Sprintf("host-%d.example", i))
	}
	if current := crawler.gateFor("active.example"); current != gate {
		t.Fatal("active host acquired a second gate")
	}
	crawler.gatesMu.Lock()
	count := len(crawler.gates)
	crawler.gatesMu.Unlock()
	if count > politeMaxHosts {
		t.Fatalf("inactive gates exceeded bound: %d", count)
	}
}

func TestCrawlerCancellationReleasesPacingReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crawler := NewCrawler(nil)
		gate := crawler.gateFor("paced.example")
		gate.nextAt = time.Now().Add(time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { _, err := crawler.politeAcquire(ctx, "paced.example", turnForPage); result <- err }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("pacing cancellation = %v", err)
		}
		if gate.inFlight != 0 || len(gate.queue) != 0 {
			t.Fatal("canceled pacing retained host capacity")
		}
		crawler.gatesMu.Lock()
		users := gate.users
		crawler.gatesMu.Unlock()
		if users != 0 {
			t.Fatalf("canceled pacing retained %d gate references", users)
		}
	})
}

func TestCrawlerQueuedRequestHonorsNewCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crawler := NewCrawler(nil)
		gate := crawler.gateFor("paced.example")
		gate.nextAt = time.Now().Add(time.Hour)
		result := make(chan error, 1)
		go func() { _, err := crawler.politeAcquire(t.Context(), "paced.example", turnForPage); result <- err }()
		synctest.Wait()
		crawler.politeRecord("paced.example", 429, "30")
		if err := <-result; !errors.Is(err, errHostCoolingDown) {
			t.Fatalf("queued request ignored cooldown: %v", err)
		}
		if gate.inFlight != 0 || len(gate.queue) != 0 {
			t.Fatal("cooldown rejection retained host capacity")
		}
	})
}

func TestConcurrentRegistrySearchesKeepTheirTransportAndCache(t *testing.T) {
	type fixture struct {
		registry *Registry
		calls    atomic.Int32
		url      string
	}
	fixtures := []*fixture{{url: "https://example.com/left"}, {url: "https://example.com/right"}}
	for _, item := range fixtures {
		item.registry = NewRegistry(testCatalog(t), func(_ context.Context, _ outboundhttp.Request) (outboundhttp.Response, error) {
			item.calls.Add(1)
			body, err := json.Marshal(map[string]any{"web": map[string]any{"results": []map[string]string{{"url": item.url, "title": "Widget guide", "description": "Widget guide"}}}})
			return outboundhttp.Response{Status: http.StatusOK, Body: body}, err
		})
		item.registry.registerREST(braveRESTSpec(), KindKeyed)
	}
	done := make(chan error, len(fixtures))
	for _, item := range fixtures {
		go func() {
			opts := SearchOptions{Registry: item.registry, Query: "widget guide", Settings: Settings{Keys: map[string]string{"brave": "key"}, EnabledProviders: []string{"brave"}}}
			for i := 0; i < 2; i++ {
				result := Search(t.Context(), opts)
				if !result.OK || len(result.Results) != 1 || result.Results[0].URL != item.url || result.RepeatSearch != (i == 1) {
					done <- fmt.Errorf("runtime %s search %d: %+v", item.url, i, result)
					return
				}
			}
			if item.calls.Load() != 1 {
				done <- fmt.Errorf("runtime %s made %d exchanges", item.url, item.calls.Load())
				return
			}
			done <- nil
		}()
	}
	for range fixtures {
		testutil.FailErr(t, "independent registry search", <-done)
	}
}

func TestToolRegistrationRequiresRuntimeResources(t *testing.T) {
	crawler := NewCrawler(nil)
	cases := []struct {
		name string
		deps ToolDeps
	}{
		{name: "crawler", deps: ToolDeps{}},
		{name: "discovery", deps: ToolDeps{Crawler: crawler}},
		{name: "budget", deps: ToolDeps{Crawler: crawler, Discovery: NewDiscovery(crawler)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := RegisterToolsWithFactory(tools.NewDefaultRegistry(), tc.deps, nil); err == nil {
				t.Fatal("incomplete runtime registered tools")
			}
		})
	}
	result := Search(t.Context(), SearchOptions{Query: "query", Index: testIndex(t)})
	if result.OK || result.Error == "" {
		t.Fatal("index search accepted missing discovery")
	}
}
