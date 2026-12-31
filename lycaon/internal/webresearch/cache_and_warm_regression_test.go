package webresearch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/webindex"
	"github.com/lycaon/lycaon/pkg/api"
)

type countingKeyedProvider struct {
	id    string
	calls atomic.Int32
	url   string
}

func (p *countingKeyedProvider) ID() string         { return p.id }
func (p *countingKeyedProvider) Kind() ProviderKind { return KindKeyed }
func (p *countingKeyedProvider) Configured(s Settings) bool {
	return strings.TrimSpace(s.Keys[p.id]) != ""
}
func (p *countingKeyedProvider) Search(_ context.Context, _ Settings, _ string, _ int) providerOutcome {
	p.calls.Add(1)
	return providerOutcome{
		providerID: p.id,
		ok:         true,
		hits:       []WebHit{{URL: p.url, Title: p.id, Provider: p.id}},
	}
}

func TestSearchCacheKeySeparatesEnabledAndExtraProviders(t *testing.T) {
	reg := NewRegistry(testCatalog(t), nil)
	alpha := &countingKeyedProvider{id: "alpha", url: "https://alpha.example/hit"}
	beta := &countingKeyedProvider{id: "beta", url: "https://beta.example/hit"}
	reg.Register(alpha)
	reg.Register(beta)

	keys := map[string]string{"alpha": "key-a", "beta": "key-b"}

	res1 := Search(context.Background(), SearchOptions{
		Registry: reg,
		Query:    "widget docs",
		Settings: Settings{
			Keys:             keys,
			EnabledProviders: []string{"alpha"},
		},
	})
	if !res1.OK || len(res1.Results) != 1 || res1.Results[0].URL != alpha.url {
		t.Fatalf("first search = %+v, want alpha hit", res1)
	}
	if alpha.calls.Load() != 1 || beta.calls.Load() != 0 {
		t.Fatalf("calls after first search = alpha:%d beta:%d, want 1/0", alpha.calls.Load(), beta.calls.Load())
	}

	// Unchanged selection must still hit cache.
	res2 := Search(context.Background(), SearchOptions{
		Registry: reg,
		Query:    "widget docs",
		Settings: Settings{
			Keys:             keys,
			EnabledProviders: []string{"alpha"},
		},
	})
	if !res2.OK || len(res2.Results) != 1 || res2.Results[0].URL != alpha.url {
		t.Fatalf("cached search = %+v, want cached alpha hit", res2)
	}
	if alpha.calls.Load() != 1 || beta.calls.Load() != 0 {
		t.Fatalf("calls after cached search = alpha:%d beta:%d, want 1/0", alpha.calls.Load(), beta.calls.Load())
	}

	// Switching enabled provider while both remain keyed must miss cache and hit beta.
	res3 := Search(context.Background(), SearchOptions{
		Registry: reg,
		Query:    "widget docs",
		Settings: Settings{
			Keys:             keys,
			EnabledProviders: []string{"beta"},
		},
	})
	if !res3.OK || len(res3.Results) != 1 || res3.Results[0].URL != beta.url {
		t.Fatalf("switched search = %+v, want beta hit", res3)
	}
	if alpha.calls.Load() != 1 || beta.calls.Load() != 1 {
		t.Fatalf("calls after switching provider = alpha:%d beta:%d, want 1/1", alpha.calls.Load(), beta.calls.Load())
	}

	// Separate enabled vs extra (soft) lists must also produce distinct keys.
	fpEnabled := searchSettingsFingerprint(Settings{Keys: keys, EnabledProviders: []string{"alpha"}, SoftProviderIDs: []string{"beta"}}, "")
	fpSwapped := searchSettingsFingerprint(Settings{Keys: keys, EnabledProviders: []string{"beta"}, SoftProviderIDs: []string{"alpha"}}, "")
	if fpEnabled == fpSwapped {
		t.Fatalf("searchSettingsFingerprint collapsed enabled and soft provider lists to the same key: %s", fpEnabled)
	}
}

func TestCanonicalFetchURLPreservesEscapedPathCharacters(t *testing.T) {
	gotBlob := CanonicalFetchURL("https://github.com/org/repo/blob/main/docs/c%23/what%3F.md")
	wantBlob := "https://raw.githubusercontent.com/org/repo/main/docs/c%23/what%3F.md"
	if gotBlob != wantBlob {
		t.Fatalf("CanonicalFetchURL(blob) = %q, want %q", gotBlob, wantBlob)
	}

	gotGist := CanonicalFetchURL("https://gist.github.com/user/gist%23id%3F1")
	wantGist := "https://gist.github.com/user/gist%23id%3F1/raw"
	if gotGist != wantGist {
		t.Fatalf("CanonicalFetchURL(gist) = %q, want %q", gotGist, wantGist)
	}
}

func TestWarmRunnerStackWarmContinuesOtherProjectsAfterSeedSkip(t *testing.T) {
	const docURL = "https://docs.example.test/guide.md"
	crawler := NewCrawler(func(_ context.Context, req outboundhttp.Request) (outboundhttp.Response, error) {
		if req.URL == docURL {
			body := []byte("# Project Two Docs\nDetailed documentation for project two.\n")
			return outboundhttp.Response{
				Status:      http.StatusOK,
				FinalURL:    docURL,
				ContentType: "text/markdown",
				Body:        body,
				Bytes:       int64(len(body)),
			}, nil
		}
		return outboundhttp.Response{Status: http.StatusNotFound, FinalURL: req.URL}, nil
	})
	crawler.interval = time.Millisecond
	discovery := NewDiscovery(crawler)
	discovery.slots = make(chan struct{}, 2)
	index := testIndex(t)

	// Project 1 has a dependency that triggers warmSeed, which skips with no_model.
	dir1 := t.TempDir()
	writeFile(t, dir1, "package.json", `{"dependencies":{"widget-frobnicator":"^1.0"}}`)

	// Project 2 has an HTTPS documentation URL that should still be crawled even after project 1's seed skip.
	dir2 := t.TempDir()
	writeFile(t, dir2, "README.md", "Docs at "+docURL+"\n")

	w := NewWarmer(discovery, index, nil, nil, warmTestCfg(t))
	runner := &WarmRunner{
		W:     w,
		Roots: func(context.Context) ([]string, error) { return []string{dir1, dir2}, nil },
		Live:  warmTestLive,
	}
	runner.cycle(context.Background())
	index.Flush()

	acts, err := index.RecentActivity(context.Background(), 20)
	testutil.FailErr(t, "activity", err)
	wantTopic := clipTopic(filepath.Base(dir2))
	var sawCrawlForDir2 bool
	for _, a := range acts {
		if a.Trigger == api.IndexWarmingTriggerStack && a.Tier == api.IndexWarmingTierCrawl && a.Topic == wantTopic && slices.Contains(a.Hosts, "docs.example.test") {
			sawCrawlForDir2 = true
		}
	}
	if !sawCrawlForDir2 {
		t.Fatalf("project 2 documentation crawl was skipped after project 1 seed skip; activity = %+v", acts)
	}
}

func TestWarmDeclaredURLsStaysOnNamedHosts(t *testing.T) {
	index := testIndex(t)
	index.QueuePage(context.Background(), webindex.Page{
		URL:         "https://other.example/docs/widget",
		Title:       "Widget guide on other host",
		Description: "widget frobnicator guide",
		Verified:    true,
		Origin:      webindex.OriginWarmed,
	})
	index.Flush()

	var srv2Hits atomic.Int32
	srv1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Widget guide</title></head><body>widget frobnicator guide content</body></html>`))
	}))
	t.Cleanup(srv1.Close)
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv2Hits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><head><title>Second guide</title></head><body>widget frobnicator guide content</body></html>`))
	}))
	t.Cleanup(srv2.Close)

	discovery := NewDiscovery(newTestCrawler())
	w := NewWarmer(discovery, index, nil, nil, warmTestCfg(t))

	caps := w.caps()
	caps.TurnHosts = 1
	caps.TurnProbes = 4
	secondURL := strings.Replace(srv2.URL, "127.0.0.1", "localhost", 1) + "/widget-guide-example"
	hosts, _ := w.warmCrawlTier(context.Background(), &directDiscoverer{discovery: discovery, index: index}, warmRequest{
		trigger:  api.IndexWarmingTriggerDeclaredURL,
		query:    "widget frobnicator guide",
		pageURLs: []string{srv1.URL + "/widget-guide-example", secondURL},
	}, caps)
	wantHost := urlHost(srv1.URL)
	if len(hosts) != 1 || hosts[0] != wantHost {
		t.Fatalf("retained hosts = %v, want [%s]", hosts, wantHost)
	}
	if srv2Hits.Load() != 0 {
		t.Fatalf("host beyond TurnHosts cap was probed %d times, want 0", srv2Hits.Load())
	}
}

func TestClipTopicPreservesUTF8RuneBoundaries(t *testing.T) {
	input := strings.Repeat("界", warmTopicLen)
	got := clipTopic(input)
	if !utf8.ValidString(got) {
		t.Fatalf("clipTopic split a UTF-8 character: %q", got)
	}
	if len(got) > warmTopicLen {
		t.Fatalf("clipTopic length = %d, want <= %d", len(got), warmTopicLen)
	}
	if got == "" {
		t.Fatal("clipTopic returned empty string for non-empty input")
	}
}
