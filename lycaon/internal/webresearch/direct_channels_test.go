package webresearch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/webindex"
)

type stubSeedProvider struct {
	id   string
	hits []WebHit
}

func (p *stubSeedProvider) ID() string { return p.id }

func (p *stubSeedProvider) Kind() ProviderKind { return KindKeyless }

func (p *stubSeedProvider) Configured(Settings) bool { return true }

func (p *stubSeedProvider) Search(_ context.Context, _ Settings, _ string, _ int) providerOutcome {
	return providerOutcome{providerID: p.id, ok: true, reason: "ok", hits: append([]WebHit(nil), p.hits...)}
}

type errSummarizer struct{ err error }

func (e *errSummarizer) Summarize(context.Context, string, string, int) (string, error) {
	if e.err != nil {
		return "", e.err
	}
	return "", fmt.Errorf("seed call failed")
}

var _ compaction.Summarizer = (*errSummarizer)(nil)

func testSeedSettings(enabled ...string) Settings {
	return Settings{
		EnabledProviders: append([]string{}, enabled...),
	}
}

func TestWarmOriginSkipsProviderChannels(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())

	reg := testRegistry(t, nil)
	d := &directDiscoverer{discovery: discovery,
		registry:   reg,
		settings:   testSeedSettings("hn", "wikipedia"),
		seedOrigin: searchOriginWarm,
	}
	chs := d.constructSeedChannels(seedRequest{Origin: searchOriginWarm})
	for _, ch := range chs {
		if strings.HasPrefix(ch.ID(), channelProviderPrefix) {
			t.Fatalf("warm origin must not construct provider channels, got %s", ch.ID())
		}
	}
	if len(chs) != 1 || chs[0].ID() != channelMemory {
		t.Fatalf("channels = %v want memory only", channelIDs(chs))
	}
}

func TestUserOriginConstructsProviderChannels(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())

	reg := testRegistry(t, nil)
	d := &directDiscoverer{discovery: discovery,
		registry:   reg,
		settings:   testSeedSettings("hn"),
		seedOrigin: searchOriginUser,
	}
	chs := d.constructSeedChannels(seedRequest{Origin: searchOriginUser})
	var providerCount int
	for _, ch := range chs {
		if ch.ID() == "llm" {
			t.Fatal("user-origin Search must not construct an llm channel")
		}
		if strings.HasPrefix(ch.ID(), channelProviderPrefix) {
			providerCount++
		}
	}
	if providerCount == 0 {
		t.Fatalf("user origin channels = %v want at least one provider channel", channelIDs(chs))
	}
	if len(chs) < 2 || chs[0].ID() != channelMemory {
		t.Fatalf("channels = %v want memory + provider:*", channelIDs(chs))
	}
}

func channelIDs(chs []seedChannel) []string {
	out := make([]string, 0, len(chs))
	for _, ch := range chs {
		out = append(out, ch.ID())
	}
	return out
}

func TestProviderBackedSearchWithoutModel(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())
	discovery.slots = make(chan struct{}, 1)

	srv := widgetReviewSite(t)
	d := providerBackedDiscoverer(t, discovery, "hn", "Widget frobnicator review", srv.URL+"/guide")
	hits, err := d.Search(context.Background(), DirectRequest{Query: "widget frobnicator review", MaxResults: 1})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %+v want provider-backed hit without Summarizer", hits)
	}
	if hits[0].Provider != "hn" {
		t.Fatalf("hit provider = %q want hn", hits[0].Provider)
	}
}

func TestProviderSeedChannelDedupesURL(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())
	discovery.slots = make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Widget frobnicator review</title>
			<meta name="description" content="widget frobnicator review"></head>
			<body>widget frobnicator review</body></html>`)
	}))
	t.Cleanup(srv.Close)

	pageURL := srv.URL + "/guide"
	reg := NewRegistry(testCatalog(t), nil)
	reg.Register(&stubSeedProvider{
		id: "hn",
		hits: []WebHit{{
			Title:   "Widget frobnicator review",
			URL:     pageURL,
			Snippet: "widget frobnicator review API snippet",
		}},
	})

	store, err := webindex.Open(t.Context(), filepath.Join(t.TempDir(), "web-index.db"))
	testutil.FailErr(t, "open index", err)
	t.Cleanup(func() { _ = store.Close() })
	store.QueuePage(t.Context(), webindex.Page{URL: pageURL + "/", Title: "Widget frobnicator review", Verified: true})
	store.Flush()

	d := &directDiscoverer{discovery: discovery,
		summarizer: &failIfCalledSummarizer{},
		index:      store,
		registry:   reg,
		settings:   testSeedSettings("hn"),
		seedOrigin: searchOriginUser,
	}
	hits, err := d.Search(context.Background(), DirectRequest{Query: "widget frobnicator review", MaxResults: 1})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("hits = %+v", hits)
	}
}

func TestAPISnippetFallbackAdmitsRobotsBlocked(t *testing.T) {
	crawler := newTestCrawler()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			fmt.Fprint(w, "User-agent: *\nDisallow: /\n")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	scorer := newQueryScorer("github issue widget frobnicator", nil, false, CurrentPeriod())
	hits, _, _ := crawler.verifyHits(context.Background(), []indexCandidate{
		{
			Title:         "Widget frobnicator issue",
			URL:           srv.URL + "/issues/1",
			Source:        sourceProviderSeed,
			APISnippet:    "widget frobnicator issue discussion on github",
			APIProviderID: "github",
		},
	}, scorer, 1, maxHitsPerHost)
	if len(hits) != 1 {
		t.Fatalf("hits = %+v want api-snippet fallback", hits)
	}
	if hits[0].Provider != "github" {
		t.Fatalf("provider = %q want github", hits[0].Provider)
	}
	if !strings.Contains(hits[0].Snippet, "widget frobnicator") {
		t.Fatalf("snippet = %q want API text", hits[0].Snippet)
	}
}

func TestAPISnippetFallbackRejects404WithoutRobots(t *testing.T) {
	crawler := newTestCrawler()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/robots.txt" {
			fmt.Fprint(w, "User-agent: *\nAllow: /\n")
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)

	scorer := newQueryScorer("widget frobnicator missing", nil, false, CurrentPeriod())
	hits, _, dead := crawler.verifyHits(context.Background(), []indexCandidate{
		{
			Title:      "Missing page",
			URL:        srv.URL + "/missing",
			Source:     sourceProviderSeed,
			APISnippet: "widget frobnicator missing page API text",
		},
	}, scorer, 1, maxHitsPerHost)
	if len(hits) != 0 {
		t.Fatalf("hits = %+v want none for 404", hits)
	}
	if len(dead) != 1 {
		t.Fatalf("dead = %v want one dead URL", dead)
	}
}

func TestFrontierAdmitPreservesProviderEvidenceOverMemoryCandidate(t *testing.T) {
	run := func(t *testing.T, robots string, wantHits, wantDead int) {
		t.Helper()
		crawler := newTestCrawler()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/robots.txt" {
				fmt.Fprint(w, robots)
				return
			}
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		target := srv.URL + "/docs/widget-frobnicator"
		fr := newFrontier(5, maxHitsPerHost)
		// Admit remembered memory candidate first, then provider seed for the same URL.
		fr.admit(indexCandidate{
			Title:  "Widget frobnicator",
			URL:    target,
			Source: sourceIndexMemory,
		})
		fr.admit(indexCandidate{
			Title:         "Widget frobnicator guide",
			URL:           target,
			Source:        sourceProviderSeed,
			APISnippet:    "widget frobnicator guide discussion",
			APIProviderID: "github",
		})
		if len(fr.candidates) != 1 {
			t.Fatalf("candidates = %d, want 1 merged candidate", len(fr.candidates))
		}
		scorer := newQueryScorer("widget frobnicator guide", nil, false, CurrentPeriod())
		hits, _, dead := crawler.verifyHits(context.Background(), fr.candidates, scorer, 1, maxHitsPerHost)
		if len(hits) != wantHits {
			t.Fatalf("hits = %+v, want %d", hits, wantHits)
		}
		if len(dead) != wantDead {
			t.Fatalf("dead = %v, want %d", dead, wantDead)
		}
		if wantHits == 1 && (hits[0].Provider != "github" || !strings.Contains(hits[0].Snippet, "widget frobnicator")) {
			t.Fatalf("hit = %+v, want provider github and API snippet preserved", hits[0])
		}
	}

	t.Run("robots_blocked_keeps_provider_fallback", func(t *testing.T) {
		run(t, "User-agent: *\nDisallow: /\n", 1, 0)
	})
	t.Run("not_found_still_drops_page", func(t *testing.T) {
		run(t, "User-agent: *\nAllow: /\n", 0, 1)
	})
}

func TestFrontierLateAndInFlightProviderFallbackPreservesRobotsStatus(t *testing.T) {
	type arrivalMode string
	const (
		modeProviderFirst  arrivalMode = "provider_first"
		modeProviderAfter  arrivalMode = "provider_after_probe"
		modeProviderDuring arrivalMode = "provider_during_probe"
	)

	run := func(t *testing.T, mode arrivalMode, robots string, wantHits int) {
		t.Helper()
		var probeStarted chan struct{}
		var releaseProbe chan struct{}
		if mode == modeProviderDuring {
			probeStarted = make(chan struct{})
			releaseProbe = make(chan struct{})
		}
		var robotsFetches atomic.Int32
		var pageFetches atomic.Int32
		var signaled atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/robots.txt" {
				robotsFetches.Add(1)
				if mode == modeProviderDuring && signaled.CompareAndSwap(false, true) {
					close(probeStarted)
					<-releaseProbe
				}
				fmt.Fprint(w, robots)
				return
			}
			pageFetches.Add(1)
			http.NotFound(w, r)
		}))
		t.Cleanup(srv.Close)

		discovery := NewDiscovery(newTestCrawler())
		d := &directDiscoverer{discovery: discovery}
		scorer := newQueryScorer("widget frobnicator guide", nil, false, CurrentPeriod())
		fr := newFrontier(5, maxHitsPerHost)

		memCand := indexCandidate{
			Title:  "Widget frobnicator",
			URL:    srv.URL + "/docs/widget-frobnicator/",
			Source: sourceIndexMemory,
		}
		provCand := indexCandidate{
			Title:         "Widget frobnicator guide",
			URL:           srv.URL + "/docs/widget-frobnicator",
			Source:        sourceProviderSeed,
			APISnippet:    "widget frobnicator guide discussion",
			APIProviderID: "github",
		}

		switch mode {
		case modeProviderFirst:
			fr.admit(provCand, memCand)
			fr.round(context.Background(), d, scorer, false)
		case modeProviderAfter:
			fr.admit(memCand)
			fr.round(context.Background(), d, scorer, false)
			fr.admit(provCand)
			fr.flushLateFallbacks(scorer)
		case modeProviderDuring:
			fr.admit(memCand)
			done := make(chan struct{})
			go func() {
				defer close(done)
				fr.round(context.Background(), d, scorer, false)
			}()
			testutil.AwaitClosed(t, "probe started", probeStarted)
			fr.admit(provCand)
			close(releaseProbe)
			testutil.AwaitClosed(t, "round finished", done)
			fr.flushLateFallbacks(scorer)
		}

		hits := fr.finalHits()
		if len(hits) != wantHits {
			t.Fatalf("%s: hits = %+v, want %d", mode, hits, wantHits)
		}
		if wantHits == 1 {
			if hits[0].Provider != "github" || !strings.Contains(hits[0].Snippet, "widget frobnicator") {
				t.Fatalf("%s: hit = %+v, want provider github and API snippet", mode, hits[0])
			}
			if got := pageFetches.Load(); got != 0 {
				t.Fatalf("%s: robots-blocked fallback fetched page %d times, want 0", mode, got)
			}
		}
		if got := robotsFetches.Load(); got != 1 {
			t.Fatalf("%s: robots.txt fetched %d times, want 1", mode, got)
		}
	}

	for _, mode := range []arrivalMode{modeProviderFirst, modeProviderAfter, modeProviderDuring} {
		t.Run(string(mode)+"_robots_blocked", func(t *testing.T) {
			run(t, mode, "User-agent: *\nDisallow: /\n", 1)
		})
		t.Run(string(mode)+"_not_found", func(t *testing.T) {
			run(t, mode, "User-agent: *\nAllow: /\n", 0)
		})
	}
}

func TestFrontierAdmitPairsSnippetWithItsProvider(t *testing.T) {
	fr := newFrontier(5, maxHitsPerHost)
	const target = "https://example.invalid/docs/widget"
	fr.admit(indexCandidate{
		Title:         "Widget",
		URL:           target,
		Source:        sourceProviderSeed,
		APIProviderID: "prov-a",
		APISnippet:    "",
	})
	fr.admit(indexCandidate{
		Title:         "Widget guide",
		URL:           target,
		Source:        sourceProviderSeed,
		APIProviderID: "prov-b",
		APISnippet:    "snippet from prov-b",
	})
	if len(fr.candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(fr.candidates))
	}
	got := fr.candidates[0]
	if got.APISnippet != "snippet from prov-b" || got.APIProviderID != "prov-b" {
		t.Fatalf("merged candidate = (provider=%q, snippet=%q), want (prov-b, snippet from prov-b)", got.APIProviderID, got.APISnippet)
	}
}

func TestProviderHitIngestedToIndex(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())
	discovery.slots = make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Widget frobnicator earned</title>
			<meta name="description" content="widget frobnicator earned page"></head>
			<body>widget frobnicator earned</body></html>`)
	}))
	t.Cleanup(srv.Close)

	reg := NewRegistry(testCatalog(t), nil)
	reg.Register(&stubSeedProvider{
		id: "hn",
		hits: []WebHit{{
			Title:   "Widget frobnicator earned",
			URL:     srv.URL + "/earned",
			Snippet: "widget frobnicator earned snippet",
		}},
	})

	store, err := webindex.Open(t.Context(), filepath.Join(t.TempDir(), "web-index.db"))
	testutil.FailErr(t, "open index", err)
	t.Cleanup(func() { _ = store.Close() })

	d := &directDiscoverer{discovery: discovery,
		index:      store,
		registry:   reg,
		settings:   testSeedSettings("hn"),
		seedOrigin: searchOriginUser,
	}
	if _, err := d.Search(context.Background(), DirectRequest{Query: "widget frobnicator earned", MaxResults: 1}); err != nil {
		t.Fatalf("Search: %v", err)
	}
	store.Flush()
	docs, err := store.Search(context.Background(), "widget frobnicator earned", 5)
	testutil.FailErr(t, "index search", err)
	found := false
	for _, doc := range docs {
		if strings.Contains(doc.URL, "/earned") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("index docs = %+v want ingested provider hit", docs)
	}
}

func TestPacedProviderSeedChannelSoftSkips(t *testing.T) {
	now := time.Date(2026, 7, 4, 12, 0, 0, 0, time.UTC)
	clock := now
	gate := newProviderGate("test_seed", &PacingSpec{MinIntervalMS: 60_000}, &memQuotaStore{}, func() time.Time { return clock })
	p := &gatedSearchProvider{
		inner: &stubSeedProvider{
			id: "test_seed",
			hits: []WebHit{{
				Title: "Should not run",
				URL:   "https://example.com/x",
			}},
		},
		gate:  gate,
		entry: CatalogEntry{ID: "test_seed", Pacing: &PacingSpec{MinIntervalMS: 60_000}},
	}
	if err := gate.acquire(context.Background(), false); err != nil {
		testutil.FailErr(t, "prime gate", err)
	}
	out := p.Search(withSearchDeadline(context.Background(), now.Add(time.Second)), Settings{}, "query", 5)
	if out.ok {
		t.Fatal("expected paced skip")
	}
	if out.reason != "paced" {
		t.Fatalf("reason = %q want paced", out.reason)
	}
}

func TestResolveSeedProvidersCatalogDriven(t *testing.T) {
	reg := testRegistry(t, nil)
	ids := resolveSeedProviders(Settings{}, reg)
	if len(ids) == 0 {
		t.Fatal("expected default_enabled seed providers from the catalog")
	}
	cat := reg.Catalog()
	for _, id := range ids {
		entry, ok := cat.Entry(id)
		if !ok {
			t.Fatalf("seed id %q not in catalog", id)
		}
		if !entry.DefaultEnabled || !entry.HasRole(RoleSeeds) {
			t.Fatalf("seed id %q must be default_enabled with seeds role", id)
		}
	}
	// Every results-only catalog entry (no seeds role) must stay out of the seed
	// fan-out. Derived from the catalog so new results-only providers (package
	// registries, structured APIs, etc.) are covered without editing this list.
	seedSet := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		seedSet[id] = struct{}{}
	}
	for _, entry := range cat.Entries() {
		if entry.HasRole(RoleSeeds) {
			continue
		}
		if _, isSeed := seedSet[entry.ID]; isSeed {
			t.Fatalf("results-only provider %q must not appear as a seed channel", entry.ID)
		}
	}
}
