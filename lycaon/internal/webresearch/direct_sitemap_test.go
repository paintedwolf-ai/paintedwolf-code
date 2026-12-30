package webresearch

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestFetchSitemapLinksRanksChildSitemapsByPhrase(t *testing.T) {
	crawler := newTestCrawler()

	var (
		mu    sync.Mutex
		order []string
	)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `<?xml version="1.0"?>
<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <sitemap><loc>%s/sitemap-news.xml</loc><lastmod>2026-07-01</lastmod></sitemap>
  <sitemap><loc>%s/sitemap-reviews.xml</loc><lastmod>2026-01-01</lastmod></sitemap>
</sitemapindex>`, srv.URL, srv.URL)
	})
	child := func(name, pageURL string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			order = append(order, name)
			mu.Unlock()
			fmt.Fprintf(w, `<?xml version="1.0"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <url><loc>%s</loc><lastmod>2026-06-01</lastmod></url>
</urlset>`, pageURL)
		}
	}
	mux.HandleFunc("/sitemap-news.xml", child("news", srv.URL+"/news/daily-roundup"))
	mux.HandleFunc("/sitemap-reviews.xml", child("reviews", srv.URL+"/reviews/steam-machine-review"))

	links := crawler.fetchSitemapLinks(context.Background(), srv.URL+"/sitemap.xml", maxSitemapIndexDepth, []string{"steam machine", "reviews"})
	if len(links) != 2 {
		t.Fatalf("links = %+v want both children crawled", links)
	}
	mu.Lock()
	defer mu.Unlock()
	// The phrase-matching reviews section must be fetched before the fresher
	// but off-topic news section — that order decides which child wins when
	// the per-site budget runs out on large sites.
	if len(order) != 2 || order[0] != "reviews" {
		t.Fatalf("fetch order = %v want reviews first", order)
	}
}

func TestRankSiteLinksKeepsDocumentOrderOnFullTies(t *testing.T) {
	// Polygon-style sitemap index: no lastmod, newest month listed first. An
	// alphabetical tie-break would fetch 2023 before 2026-07.
	links := []siteIndexLink{
		{URL: "https://example.com/sitemap-2026-07-part1-articles.xml", Title: "sitemap 2026 07 part1 articles"},
		{URL: "https://example.com/sitemap-2026-06-part1-articles.xml", Title: "sitemap 2026 06 part1 articles"},
		{URL: "https://example.com/sitemap-2023-01-part1-articles.xml", Title: "sitemap 2023 01 part1 articles"},
	}
	ranked := rankSiteLinks(links, []string{"steam machine reviews"})
	for i, want := range links {
		if ranked[i].URL != want.URL {
			t.Fatalf("ranked[%d] = %s want document order preserved: %+v", i, ranked[i].URL, ranked)
		}
	}
}

func TestHostCrawlerDrainsEveryHost(t *testing.T) {
	discovery := NewDiscovery(newTestCrawler())
	discovery.slots = make(chan struct{}, 2)
	sitemap := func(host string, n int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < n; i++ {
				fmt.Fprintf(w, `<url><loc>%s/page-%d</loc></url>`, host, i)
			}
			fmt.Fprint(w, `</urlset>`)
		}
	}
	newSite := func() string {
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		mux.HandleFunc("/sitemap.xml", sitemap(srv.URL, maxSitemapFetch))
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
		return srv.URL
	}
	seeds := []string{newSite(), newSite(), newSite()}
	hostCrawler := newHostCrawler(context.Background(), discovery)
	defer hostCrawler.releaseSlot()
	for _, seed := range seeds {
		hostCrawler.launch(seed, []string{"widget docs"})
	}
	var pool []indexCandidate
	for hostCrawler.pending() || hostCrawler.undrained() {
		pool = append(pool, hostCrawler.drain()...)
		if hostCrawler.pending() {
			<-hostCrawler.updates
		}
	}
	counts := map[string]int{}
	for _, c := range pool {
		counts[urlHost(c.URL)]++
	}
	// Every launched host's pool drains in full — no barrier, no crowding.
	for _, seed := range seeds {
		host := urlHost(seed)
		if counts[host] != maxSitemapFetch {
			t.Fatalf("host %s drained %d of %d links: %v", host, counts[host], maxSitemapFetch, counts)
		}
	}
}

func TestFetchSitemapLinksReadsNewsTitles(t *testing.T) {
	crawler := newTestCrawler()

	body := `<?xml version="1.0"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"
        xmlns:news="http://www.google.com/schemas/sitemap-news/0.9">
  <url>
    <loc>https://news.example.com/2026/07/steam-machine-verdict</loc>
    <news:news>
      <news:publication><news:name>Example News</news:name></news:publication>
      <news:publication_date>2026-07-01T08:00:00Z</news:publication_date>
      <news:title>Steam Machine verdict: worth it?</news:title>
    </news:news>
  </url>
</urlset>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)

	links := crawler.fetchSitemapLinks(context.Background(), srv.URL+"/news-sitemap.xml", 1, nil)
	if len(links) != 1 {
		t.Fatalf("links = %+v want 1", links)
	}
	if links[0].Title != "Steam Machine verdict: worth it?" {
		t.Fatalf("title = %q want declared news headline", links[0].Title)
	}
	if links[0].Date.IsZero() || links[0].Date.Format("2006-01-02") != "2026-07-01" {
		t.Fatalf("date = %v want news publication date", links[0].Date)
	}
}

func TestSiteIndexCacheRanksUncutPagesForEachQueryInBothOrders(t *testing.T) {
	runOrder := func(t *testing.T, firstPhrase, firstSlug, secondPhrase, secondSlug string) {
		t.Helper()
		discovery := NewDiscovery(newTestCrawler())
		discovery.slots = make(chan struct{}, 2)

		var (
			mu          sync.Mutex
			sitemapHits int
		)
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			sitemapHits++
			mu.Unlock()
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			fmt.Fprintf(w, `<url><loc>%s/docs/alpha-widget-guide</loc></url>`, srv.URL)
			for i := 0; i < maxSitemapFetch+40; i++ {
				fmt.Fprintf(w, `<url><loc>%s/filler/page-%03d</loc></url>`, srv.URL, i)
			}
			fmt.Fprintf(w, `<url><loc>%s/docs/beta-gizmo-manual</loc></url>`, srv.URL)
			fmt.Fprint(w, `</urlset>`)
		})
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })

		drainFor := func(phrase string) []indexCandidate {
			hc := newHostCrawler(context.Background(), discovery)
			defer hc.releaseSlot()
			hc.launch(srv.URL, []string{phrase})
			var pool []indexCandidate
			for hc.pending() || hc.undrained() {
				pool = append(pool, hc.drain()...)
				if hc.pending() {
					<-hc.updates
				}
			}
			return pool
		}
		hasSlug := func(pool []indexCandidate, slug string) bool {
			for _, c := range pool {
				if c.URL == srv.URL+slug {
					return true
				}
			}
			return false
		}

		pool1 := drainFor(firstPhrase)
		if len(pool1) != maxSitemapFetch {
			t.Fatalf("first query returned %d candidates, want %d", len(pool1), maxSitemapFetch)
		}
		if !hasSlug(pool1, firstSlug) {
			t.Fatalf("first query (%q) missed target %s", firstPhrase, firstSlug)
		}

		pool2 := drainFor(secondPhrase)
		if len(pool2) != maxSitemapFetch {
			t.Fatalf("second query returned %d candidates, want %d", len(pool2), maxSitemapFetch)
		}
		if !hasSlug(pool2, secondSlug) {
			t.Fatalf("second query (%q) missed target %s from cached site index", secondPhrase, secondSlug)
		}

		mu.Lock()
		hits := sitemapHits
		mu.Unlock()
		if hits != 1 {
			t.Fatalf("sitemap fetches = %d, want 1 (cached across queries)", hits)
		}
	}

	t.Run("alpha_then_beta", func(t *testing.T) {
		runOrder(t, "alpha widget", "/docs/alpha-widget-guide", "beta gizmo", "/docs/beta-gizmo-manual")
	})
	t.Run("beta_then_alpha", func(t *testing.T) {
		runOrder(t, "beta gizmo", "/docs/beta-gizmo-manual", "alpha widget", "/docs/alpha-widget-guide")
	})
}

func TestFetchSitemapLinksRanksBeforeCuttingPastCachedBound(t *testing.T) {
	t.Run("single_page", func(t *testing.T) {
		crawler := newTestCrawler()
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		target := srv.URL + "/docs/late-needle-target"
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < maxSitemapCached+25; i++ {
				fmt.Fprintf(w, `<url><loc>%s/filler/page-%04d</loc></url>`, srv.URL, i)
			}
			fmt.Fprintf(w, `<url><loc>%s</loc></url>`, target)
			for i := 0; i < 24; i++ {
				fmt.Fprintf(w, `<url><loc>%s/tail/page-%04d</loc></url>`, srv.URL, i)
			}
			fmt.Fprint(w, `</urlset>`)
		})

		links := crawler.fetchSitemapLinks(context.Background(), srv.URL+"/sitemap.xml", 1, []string{"late needle"})
		if len(links) != maxSitemapCached {
			t.Fatalf("len(links) = %d, want %d", len(links), maxSitemapCached)
		}
		found := false
		for _, link := range links {
			if link.URL == target {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("target %s after position %d was dropped before ranking", target, maxSitemapCached)
		}
	})

	t.Run("across_multiple_pages", func(t *testing.T) {
		crawler := newTestCrawler()
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		target := srv.URL + "/docs/second-page-needle"
		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `<?xml version="1.0"?>
<sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
  <sitemap><loc>%s/part-1.xml</loc></sitemap>
  <sitemap><loc>%s/part-2.xml</loc></sitemap>
</sitemapindex>`, srv.URL, srv.URL)
		})
		mux.HandleFunc("/part-1.xml", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < 1500; i++ {
				fmt.Fprintf(w, `<url><loc>%s/p1/page-%04d</loc></url>`, srv.URL, i)
			}
			fmt.Fprint(w, `</urlset>`)
		})
		mux.HandleFunc("/part-2.xml", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 0; i < 1000; i++ {
				fmt.Fprintf(w, `<url><loc>%s/p2/page-%04d</loc></url>`, srv.URL, i)
			}
			fmt.Fprintf(w, `<url><loc>%s</loc></url>`, target)
			fmt.Fprint(w, `</urlset>`)
		})

		links := crawler.fetchSitemapLinks(context.Background(), srv.URL+"/sitemap.xml", maxSitemapIndexDepth, []string{"second page needle"})
		if len(links) != maxSitemapCached {
			t.Fatalf("len(links) = %d, want %d", len(links), maxSitemapCached)
		}
		found := false
		for _, link := range links {
			if link.URL == target {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("target %s in second sitemap page past position %d was dropped before ranking", target, maxSitemapCached)
		}
	})
}

func TestFetchSitemapLinksCapsLoadedChildSitemapPages(t *testing.T) {
	crawler := newTestCrawler()
	var (
		mu         sync.Mutex
		childLoads int
	)
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	totalChildren := maxSitemapChildPages + 5
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
		for i := 0; i < totalChildren; i++ {
			fmt.Fprintf(w, `<sitemap><loc>%s/child-%02d.xml</loc></sitemap>`, srv.URL, i)
		}
		fmt.Fprint(w, `</sitemapindex>`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sitemap.xml" {
			return
		}
		mu.Lock()
		childLoads++
		mu.Unlock()
		fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s/page%s</loc></url></urlset>`, srv.URL, r.URL.Path)
	})

	_ = crawler.fetchSitemapLinks(context.Background(), srv.URL+"/sitemap.xml", maxSitemapIndexDepth, nil)
	mu.Lock()
	got := childLoads
	mu.Unlock()
	if got != maxSitemapChildPages {
		t.Fatalf("loaded child sitemap pages = %d, want cap %d", got, maxSitemapChildPages)
	}
}

func TestSiteIndexCacheLoadsEleventhChildSitemapAcrossQueriesInBothOrders(t *testing.T) {
	runOrder := func(t *testing.T, firstPhrase, firstSlug, secondPhrase, secondSlug string) {
		t.Helper()
		discovery := NewDiscovery(newTestCrawler())
		discovery.slots = make(chan struct{}, 2)

		var (
			mu      sync.Mutex
			fetches = map[string]int{}
		)
		mux := http.NewServeMux()
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			fetches[r.URL.Path]++
			mu.Unlock()
			fmt.Fprint(w, `<?xml version="1.0"?><sitemapindex xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">`)
			for i := 1; i <= maxSitemapChildPages; i++ {
				fmt.Fprintf(w, `<sitemap><loc>%s/sitemap-alpha-%02d.xml</loc></sitemap>`, srv.URL, i)
			}
			fmt.Fprintf(w, `<sitemap><loc>%s/sitemap-beta-11.xml</loc></sitemap>`, srv.URL)
			fmt.Fprint(w, `</sitemapindex>`)
		})
		for i := 1; i <= maxSitemapChildPages; i++ {
			path := fmt.Sprintf("/sitemap-alpha-%02d.xml", i)
			page := fmt.Sprintf("/docs/alpha-topic-%02d", i)
			mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				fetches[r.URL.Path]++
				mu.Unlock()
				fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s%s</loc></url></urlset>`, srv.URL, page)
			})
		}
		mux.HandleFunc("/sitemap-beta-11.xml", func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			fetches[r.URL.Path]++
			mu.Unlock()
			fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s/docs/beta-target</loc></url></urlset>`, srv.URL)
		})
		mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })

		drainFor := func(phrase string) []indexCandidate {
			hc := newHostCrawler(context.Background(), discovery)
			defer hc.releaseSlot()
			hc.launch(srv.URL, []string{phrase})
			var pool []indexCandidate
			for hc.pending() || hc.undrained() {
				pool = append(pool, hc.drain()...)
				if hc.pending() {
					<-hc.updates
				}
			}
			return pool
		}
		hasSlug := func(pool []indexCandidate, slug string) bool {
			for _, c := range pool {
				if c.URL == srv.URL+slug {
					return true
				}
			}
			return false
		}

		pool1 := drainFor(firstPhrase)
		if !hasSlug(pool1, firstSlug) {
			t.Fatalf("first query (%q) missed target %s", firstPhrase, firstSlug)
		}
		pool2 := drainFor(secondPhrase)
		if !hasSlug(pool2, secondSlug) {
			t.Fatalf("second query (%q) missed target %s across cached child sitemaps", secondPhrase, secondSlug)
		}

		mu.Lock()
		defer mu.Unlock()
		if fetches["/sitemap.xml"] != 1 {
			t.Fatalf("/sitemap.xml fetched %d times, want 1", fetches["/sitemap.xml"])
		}
		for path, count := range fetches {
			if count > 1 {
				t.Fatalf("sitemap %s fetched %d times, want <= 1", path, count)
			}
		}
	}

	t.Run("alpha_then_beta", func(t *testing.T) {
		runOrder(t, "alpha topic", "/docs/alpha-topic-01", "beta target", "/docs/beta-target")
	})
	t.Run("beta_then_alpha", func(t *testing.T) {
		runOrder(t, "beta target", "/docs/beta-target", "alpha topic", "/docs/alpha-topic-01")
	})
}

func TestDiscoverSiteIndexesFetchesSitemapConcurrentlyWithHangingHomepage(t *testing.T) {
	crawler := newTestCrawler()
	sitemapFetched := make(chan struct{})
	var once sync.Once
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(sitemapFetched) })
		fmt.Fprintf(w, `<?xml version="1.0"?><urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s/docs/concurrent-target</loc></url></urlset>`, srv.URL)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			// Block homepage until /sitemap.xml has already been requested; if /sitemap.xml
			// waited for the homepage to finish, this would never unblock.
			select {
			case <-sitemapFetched:
			case <-r.Context().Done():
				return
			}
			http.NotFound(w, r)
			return
		}
		http.NotFound(w, r)
	})

	cands := crawler.discoverSiteIndexes(context.Background(), srv.URL, []string{"concurrent target"})
	found := false
	for _, c := range cands {
		if c.URL == srv.URL+"/docs/concurrent-target" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("sitemap target missing when homepage blocked on concurrent sitemap fetch: %+v", cands)
	}
}

func TestSitemapCacheBoundsTotalStoredLinks(t *testing.T) {
	cache := newSitemapCache(siteIndexCacheTTL, 100, 10)
	makeEntry := func(n int) cachedSitemap {
		links := make([]siteIndexLink, n)
		for i := range n {
			links[i] = siteIndexLink{URL: fmt.Sprintf("https://example.invalid/%d", i)}
		}
		return cachedSitemap{links: links}
	}
	cache.put("a", makeEntry(6))
	cache.put("b", makeEntry(6))
	if _, ok := cache.get("a"); ok {
		t.Fatal("expected oldest entry evicted to stay within total link bound")
	}
	if _, ok := cache.get("b"); !ok {
		t.Fatal("expected newest entry retained within total link bound")
	}
	if cache.totalLinks > 10 {
		t.Fatalf("totalLinks = %d, want <= 10", cache.totalLinks)
	}
}
