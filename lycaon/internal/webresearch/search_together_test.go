package webresearch

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// pageProvider answers a query with one page of its own.
type pageProvider struct {
	id      string
	snippet string
	empty   bool
	mu      sync.Mutex
	asked   []string
}

func (p *pageProvider) ID() string               { return p.id }
func (p *pageProvider) Configured(Settings) bool { return true }
func (p *pageProvider) Search(ctx context.Context, _ Settings, query string, _ int) providerOutcome {
	p.mu.Lock()
	p.asked = append(p.asked, query)
	p.mu.Unlock()
	select {
	case <-time.After(100 * time.Millisecond):
	case <-ctx.Done():
		return providerOutcome{providerID: p.id, reason: ReasonCut}
	}
	out := providerOutcome{providerID: p.id, ok: true, reason: ReasonOK}
	if !p.empty {
		out.hits = []WebHit{{
			Title: query, URL: "https://" + p.id + ".example/" + strings.ReplaceAll(query, " ", "-"), Snippet: p.snippet, Provider: p.id,
		}}
	}
	return out
}

// pacedSearches returns a search over the providers "quick" and "slow", of
// which slow accepts one request in each interval.
func pacedSearches(t *testing.T, interval time.Duration, settings Settings, snippet string) func(query string) WebSearchResult {
	t.Helper()
	stageCatalogYAML(t, fmt.Sprintf(`
providers:
  - id: quick
    kind: keyless
    label: Quick
    hint: quick
    test_query: t
    default_endpoint: https://quick.example
    roles: [results, seeds]
    default_enabled: true
  - id: slow
    kind: keyless
    label: Slow
    hint: slow
    test_query: t
    default_endpoint: https://slow.example
    roles: [results, seeds]
    default_enabled: true
    pacing:
      min_interval_ms: %d
`, interval.Milliseconds()))
	cat, err := LoadCatalog()
	testutil.FailErr(t, "load catalog", err)
	reg := NewRegistry(cat, nil)
	for _, id := range []string{"quick", "slow"} {
		reg.registerProvider(&pageProvider{id: id, snippet: snippet})
	}
	crawler := NewCrawler(func(_ context.Context, request outboundhttp.Request) (outboundhttp.Response, error) {
		_, path, _ := strings.Cut(strings.TrimPrefix(request.URL, "https://"), "/")
		if !strings.HasPrefix(path, "widget-") {
			return outboundhttp.Response{Status: http.StatusNotFound, FinalURL: request.URL}, nil
		}
		words := strings.ReplaceAll(path, "-", " ")
		body := "<html><head><title>" + words + "</title></head><body><h1>" + words + "</h1><p>" + strings.Repeat(words+" in detail. ", 30) + "</p></body></html>"
		return outboundhttp.Response{Status: http.StatusOK, FinalURL: request.URL, ContentType: "text/html", Body: []byte(body)}, nil
	})
	discovery := NewDiscovery(crawler)
	return func(query string) WebSearchResult {
		return Search(t.Context(), SearchOptions{
			Discovery: discovery, Query: query, Limit: 5, Settings: settings, Registry: reg,
			Discoverer: &directDiscoverer{discovery: discovery, registry: reg, settings: settings, seedOrigin: searchOriginUser},
		})
	}
}

func resultURLs(result WebSearchResult) []string {
	var urls []string
	for _, hit := range result.Results {
		urls = append(urls, hit.URL)
	}
	slices.Sort(urls)
	return urls
}

// Searches side by side find what they find one after another.
func TestSearchesTogetherFindWhatTheyFindAlone(t *testing.T) {
	queries := []string{"widget frobnicator one", "widget frobnicator two", "widget frobnicator three", "widget frobnicator four"}
	for name, tc := range map[string]struct {
		settings Settings
		snippet  string
	}{
		"direct search":                    {settings: Settings{EnabledProviders: []string{string(api.WebSearchProviderDirect)}}},
		"direct search with descriptions":  {settings: Settings{EnabledProviders: []string{string(api.WebSearchProviderDirect)}}, snippet: "About the widget frobnicator."},
		"chosen providers":                 {settings: Settings{EnabledProviders: []string{"quick", "slow"}}},
		"fallbacks of an empty own search": {settings: Settings{EnabledProviders: []string{"absent"}, SoftProviderIDs: []string{"quick", "slow"}}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				alone := pacedSearches(t, 6*time.Second, tc.settings, tc.snippet)
				want := make([][]string, len(queries))
				for i, query := range queries {
					want[i] = resultURLs(alone(query))
					if len(want[i]) != 2 {
						t.Fatalf("%q alone found %v, want a page of each provider", query, want[i])
					}
				}
				together := pacedSearches(t, 6*time.Second, tc.settings, tc.snippet)
				got := make([][]string, len(queries))
				var wg sync.WaitGroup
				for i, query := range queries {
					wg.Go(func() { got[i] = resultURLs(together(query)) })
				}
				wg.Wait()
				for i, query := range queries {
					if !slices.Equal(got[i], want[i]) {
						t.Errorf("%q together found %v, alone %v", query, got[i], want[i])
					}
				}
			})
		})
	}
}

// A source whose turn comes after the search's end is named at once.
func TestSearchNamesASourceWithoutATurn(t *testing.T) {
	for name, settings := range map[string]Settings{
		"direct search":    {EnabledProviders: []string{string(api.WebSearchProviderDirect)}},
		"chosen providers": {EnabledProviders: []string{"quick", "slow"}},
		"fallbacks":        {EnabledProviders: []string{"absent"}, SoftProviderIDs: []string{"quick", "slow"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				search := pacedSearches(t, 2*directChainTimeout, settings, "")
				search("widget frobnicator one")
				start := time.Now()
				result := search("widget frobnicator two")
				if !result.Partial || !slices.Contains(result.ProvidersSkipped, SkippedProvider{Provider: "slow", Reason: ReasonPaced}) {
					t.Errorf("result = %+v, want slow named as paced", result)
				}
				if waited := time.Since(start); waited >= directChainTimeout/2 {
					t.Errorf("waited %v for a source without a turn", waited)
				}
			})
		})
	}
}

// A shorter query is no reason to wait for the search's own pacing, and the
// provider's answer to the whole query stands.
func TestShorterQueryDoesNotLengthenASearch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &pageProvider{id: "p", empty: true}
		provider := &queryBackoffProvider{minWords: 1, inner: &gatedSearchProvider{
			inner: inner, entry: CatalogEntry{ID: "p"}, gate: newProviderGate("p", &PacingSpec{MinIntervalMS: 6000}, nil, nil),
		}}
		start := time.Now()
		out := provider.Search(withSearchStats(t.Context(), newSearchStats("one")), Settings{}, "widget frobnicator one", 5)
		if !out.ok || len(inner.asked) != 1 || time.Since(start) >= 6*time.Second {
			t.Errorf("outcome = %+v after %v, asked %q, want the answer to the whole query", out, time.Since(start), inner.asked)
		}
	})
}

// Pages that several searches read at one host cost none of them its pages.
func TestSearchesReadTheirPagesAtASharedHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const pages = 6
		crawler := NewCrawler(pacedSite("User-agent: *\nCrawl-delay: 1\n", nil))
		_, err := crawler.robotsFor(t.Context(), pacedHost+"/")
		testutil.FailErr(t, "read robots.txt", err)
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				ctx := withSearchStats(t.Context(), newSearchStats(fmt.Sprint(i)))
				for page, probe := range probePages(ctx, crawler, pages) {
					if !probe.live {
						t.Errorf("search %d did not read page %d: %+v", i, page, probe)
					}
				}
			})
		}
		wg.Wait()
	})
}
