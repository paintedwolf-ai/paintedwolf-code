package webresearch

import (
	"context"
	"encoding/xml"
	"sort"
	"strings"
	"sync"
	"time"
)

type cachedSitemap struct {
	isIndex  bool
	children []siteIndexLink
	links    []siteIndexLink
}

func (c cachedSitemap) linkCount() int {
	return len(c.children) + len(c.links)
}

type sitemapCacheEntry struct {
	value     cachedSitemap
	expiresAt time.Time
}

type sitemapCache struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	maxLinks   int
	totalLinks int
	entries    map[string]sitemapCacheEntry
	order      []string
}

func newSitemapCache(ttl time.Duration, maxEntries, maxLinks int) *sitemapCache {
	return &sitemapCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		maxLinks:   maxLinks,
		entries:    make(map[string]sitemapCacheEntry),
	}
}

func (c *sitemapCache) get(key string) (cachedSitemap, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.entries[key]
	if !ok {
		return cachedSitemap{}, false
	}
	if time.Now().After(item.expiresAt) {
		c.deleteLocked(key)
		return cachedSitemap{}, false
	}
	return item.value, true
}

func (c *sitemapCache) put(key string, value cachedSitemap) {
	count := value.linkCount()
	if count <= 0 || count > c.maxLinks {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; exists {
		c.deleteLocked(key)
	}
	for len(c.order) > 0 && (len(c.entries) >= c.maxEntries || c.totalLinks+count > c.maxLinks) {
		oldest := c.order[0]
		c.deleteLocked(oldest)
	}
	c.entries[key] = sitemapCacheEntry{value: value, expiresAt: time.Now().Add(c.ttl)}
	c.order = append(c.order, key)
	c.totalLinks += count
}

func (c *sitemapCache) deleteLocked(key string) {
	item, ok := c.entries[key]
	if !ok {
		return
	}
	delete(c.entries, key)
	c.totalLinks -= item.value.linkCount()
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

type siteIndexBase struct {
	robotsBody  string
	sitemapURLs []string
	staticLinks []indexCandidate
	hubLinks    []indexCandidate
}

func (crawler *Crawler) loadSitemap(ctx context.Context, sitemapURL string) (cachedSitemap, bool) {
	if crawler.sitemaps != nil {
		if entry, ok := crawler.sitemaps.get(sitemapURL); ok {
			return entry, true
		}
	}
	body, err := crawler.fetchTextURL(ctx, sitemapURL)
	if err != nil {
		return cachedSitemap{}, false
	}
	var entry cachedSitemap
	if strings.Contains(body, "<sitemapindex") {
		var idx struct {
			Sitemaps []struct {
				Loc     string `xml:"loc"`
				LastMod string `xml:"lastmod"`
			} `xml:"sitemap"`
		}
		if err := xml.Unmarshal([]byte(body), &idx); err != nil {
			return cachedSitemap{}, false
		}
		children := make([]siteIndexLink, 0, len(idx.Sitemaps))
		for _, sm := range idx.Sitemaps {
			loc := strings.TrimSpace(sm.Loc)
			if loc == "" {
				continue
			}
			children = append(children, siteIndexLink{URL: loc, Title: sitemapTitle(loc), Date: parseWebDate(sm.LastMod)})
			if len(children) >= maxSitemapRawLinks {
				break
			}
		}
		entry = cachedSitemap{isIndex: true, children: children}
	} else {
		var set struct {
			URLs []struct {
				Loc     string `xml:"loc"`
				LastMod string `xml:"lastmod"`
				// Extension metadata improves ranking beyond the URL slug.
				News struct {
					Title   string `xml:"title"`
					PubDate string `xml:"publication_date"`
				} `xml:"news"`
			} `xml:"url"`
		}
		if err := xml.Unmarshal([]byte(body), &set); err != nil {
			return cachedSitemap{}, false
		}
		links := make([]siteIndexLink, 0, len(set.URLs))
		for _, u := range set.URLs {
			loc := strings.TrimSpace(u.Loc)
			if loc == "" {
				continue
			}
			title := strings.TrimSpace(u.News.Title)
			if title == "" {
				title = sitemapTitle(loc)
			}
			date := parseWebDate(u.LastMod)
			if date.IsZero() {
				date = parseWebDate(u.News.PubDate)
			}
			links = append(links, siteIndexLink{URL: loc, Title: title, Date: date})
			if len(links) >= maxSitemapRawLinks {
				break
			}
		}
		entry = cachedSitemap{links: links}
	}
	if crawler.sitemaps != nil && ctx.Err() == nil && (len(entry.children) > 0 || len(entry.links) > 0) {
		crawler.sitemaps.put(sitemapURL, entry)
	}
	return entry, true
}

func (crawler *Crawler) fetchSitemapLinks(ctx context.Context, sitemapURL string, depth int, rankPhrases []string) []siteIndexLink {
	if depth <= 0 || sitemapURL == "" {
		return nil
	}
	entry, ok := crawler.loadSitemap(ctx, sitemapURL)
	if !ok {
		return nil
	}
	if entry.isIndex {
		// Query-relevant child sitemaps first (a "/sitemap-reviews.xml" section
		// beats yesterday's news dump for a review query), then recency, so the
		// per-site fetch budget is spent on the sections most likely to match.
		var out []siteIndexLink
		loaded := 0
		for _, child := range rankSiteLinks(entry.children, rankPhrases) {
			if loaded >= maxSitemapChildPages {
				break
			}
			loaded++
			out = append(out, crawler.fetchSitemapLinks(ctx, child.URL, depth-1, rankPhrases)...)
		}
		ranked := rankSiteLinks(out, rankPhrases)
		if len(ranked) > maxSitemapCached {
			ranked = ranked[:maxSitemapCached]
		}
		return ranked
	}
	ranked := rankSiteLinks(entry.links, rankPhrases)
	if len(ranked) > maxSitemapCached {
		ranked = ranked[:maxSitemapCached]
	}
	return ranked
}

// rankIndexCandidates orders cached site candidates for a query without mutating
// the cached slice, returning at most limit entries when limit > 0.
func rankIndexCandidates(candidates []indexCandidate, rankPhrases []string, limit int) []indexCandidate {
	if len(candidates) == 0 {
		return nil
	}
	if len(rankPhrases) == 0 {
		if limit > 0 && len(candidates) > limit {
			return append([]indexCandidate(nil), candidates[:limit]...)
		}
		return append([]indexCandidate(nil), candidates...)
	}
	texts := make([]string, len(candidates))
	for i, c := range candidates {
		texts[i] = strings.ToLower(c.Title + " " + c.URL)
	}
	rankPhrases = keepDiscriminatingPhrases(rankPhrases, texts)
	type scored struct {
		cand  indexCandidate
		score int
	}
	scoredCands := make([]scored, len(candidates))
	for i, c := range candidates {
		text := texts[i]
		score := 0
		for _, phrase := range rankPhrases {
			if strings.Contains(text, phrase) {
				score += len([]rune(phrase))
			}
		}
		scoredCands[i] = scored{cand: c, score: score}
	}
	sort.SliceStable(scoredCands, func(i, j int) bool {
		if scoredCands[i].score != scoredCands[j].score {
			return scoredCands[i].score > scoredCands[j].score
		}
		return scoredCands[i].cand.Date.After(scoredCands[j].cand.Date)
	})
	n := len(scoredCands)
	if limit > 0 && n > limit {
		n = limit
	}
	out := make([]indexCandidate, n)
	for i := range n {
		out[i] = scoredCands[i].cand
	}
	return out
}

// rankSiteLinks orders index URLs so query-relevant paths surface within the
// per-site fetch budget. Matching uses whole phrases from the query and seed
// plan — not host-side word splitting — and phrases that match most of this
// link set are ignored: they separate nothing here.
func rankSiteLinks(links []siteIndexLink, rankPhrases []string) []siteIndexLink {
	if len(links) == 0 || len(rankPhrases) == 0 {
		return links
	}
	texts := make([]string, len(links))
	for i, link := range links {
		texts[i] = strings.ToLower(link.Title + " " + link.URL)
	}
	rankPhrases = keepDiscriminatingPhrases(rankPhrases, texts)
	type scored struct {
		link  siteIndexLink
		score int
	}
	scoredLinks := make([]scored, len(links))
	for i, link := range links {
		text := texts[i]
		score := 0
		for _, phrase := range rankPhrases {
			if strings.Contains(text, phrase) {
				score += len([]rune(phrase))
			}
		}
		scoredLinks[i] = scored{link: link, score: score}
	}
	// Full ties keep input order (stable sort): indexes and feeds list entries
	// newest-first, and an alphabetical tie-break would fetch "sitemap-2023-…"
	// before "sitemap-2026-07-…" on sites whose sitemap index omits lastmod.
	sort.SliceStable(scoredLinks, func(i, j int) bool {
		if scoredLinks[i].score != scoredLinks[j].score {
			return scoredLinks[i].score > scoredLinks[j].score
		}
		return scoredLinks[i].link.Date.After(scoredLinks[j].link.Date)
	})
	out := make([]siteIndexLink, len(links))
	for i, s := range scoredLinks {
		out[i] = s.link
	}
	return out
}

const maxSnippetLen = 320

const (
	maxSitemapFetch       = 100
	maxSitemapCached      = 2000
	maxSitemapChildPages  = 10
	maxSitemapIndexDepth  = 2
	maxRobotsSitemaps     = 5
	maxRSSItems           = 30
	maxHubLinks           = 60
	directSearchUserAgent = "painted-wolf-code-search/1.0"

	// siteCrawlTimeout hard-bounds one site's best-effort index crawl so large
	// sitemap trees leave chain budget for the LLM calls and verification.
	siteCrawlTimeout = 18 * time.Second

	// siteIndexCacheTTL amortizes the crawl across a research session: agents
	// issue bursts of queries over the same hosts, and sitemaps/feeds do not
	// change minute-to-minute.
	siteIndexCacheTTL             = 15 * time.Minute
	siteIndexCacheMaxHosts        = 64
	siteSitemapCacheMaxEntries    = 512
	siteSitemapCacheMaxTotalLinks = 50000
	maxSitemapRawLinks            = 10000
)

// indexCandidate is a page URL discovered from a site index.
type indexCandidate struct {
	Title  string
	URL    string
	Notes  string
	Source candidateSource
	// ChannelID attributes the first seed channel that contributed this URL.
	ChannelID string
	// APISnippet retains provider search metadata for robots-blocked fallback.
	APISnippet string
	// APIProviderID is the catalog id when Source is provider_seed.
	APIProviderID string
	// Score is the rank score assigned by queryScorer.rankCandidate.
	Score float64
	// Date is the page's lastmod/pubDate when the index declared one.
	Date time.Time
}

type siteIndexLink struct {
	Title string
	URL   string
	Notes string
	Date  time.Time
}

func filterLinksByRobots(robotsBody string, links []siteIndexLink, source candidateSource) []indexCandidate {
	var out []indexCandidate
	for _, link := range links {
		if !urlAllowedByRobots(robotsBody, link.URL) {
			continue
		}
		out = append(out, indexCandidate{
			Title:  link.Title,
			URL:    link.URL,
			Notes:  link.Notes,
			Source: source,
			Date:   link.Date,
		})
	}
	return out
}

func (crawler *Crawler) discoverSiteIndexes(ctx context.Context, siteBase string, rankPhrases []string) []indexCandidate {
	ctx, cancel := context.WithTimeout(ctx, siteCrawlTimeout)
	defer cancel()

	if crawler.indexes != nil {
		if base, ok := crawler.indexes.get(siteBase); ok {
			return crawler.expandCachedSiteBase(ctx, base, rankPhrases)
		}
	}

	type probeResult struct {
		links  []siteIndexLink
		source candidateSource
	}

	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		results      []probeResult
		sitemapLinks []siteIndexLink
		sitemapURLs  []string
		homepageBody string
	)
	collect := func(links []siteIndexLink, source candidateSource) {
		if len(links) == 0 {
			return
		}
		mu.Lock()
		results = append(results, probeResult{links: links, source: source})
		mu.Unlock()
	}
	collectSitemap := func(links []siteIndexLink) {
		if len(links) == 0 {
			return
		}
		mu.Lock()
		sitemapLinks = append(sitemapLinks, links...)
		mu.Unlock()
	}

	robotsBody, err := crawler.robotsFor(ctx, siteBase)
	if err != nil || !crawler.leavesRoomForIndex(ctx, siteBase) {
		return nil
	}

	wg.Add(4)
	go func() {
		defer wg.Done()
		var inner sync.WaitGroup
		fetched := 0
		for _, sm := range robotsSitemapURLs(robotsBody, siteBase) {
			if strings.EqualFold(strings.TrimRight(sm, "/"), siteBase+"/sitemap.xml") {
				continue
			}
			if fetched >= maxRobotsSitemaps {
				break
			}
			fetched++
			sitemapURLs = append(sitemapURLs, sm)
			inner.Add(1)
			go func(sm string) {
				defer inner.Done()
				collectSitemap(crawler.fetchSitemapLinks(ctx, sm, maxSitemapIndexDepth, rankPhrases))
			}(sm)
		}
		inner.Wait()
	}()
	go func() {
		defer wg.Done()
		collect(crawler.fetchLLMsTxtLinks(ctx, siteBase+"/llms.txt"), sourceLLMsTxt)
	}()
	go func() {
		defer wg.Done()
		collectSitemap(crawler.fetchSitemapLinks(ctx, siteBase+"/sitemap.xml", maxSitemapIndexDepth, rankPhrases))
	}()
	go func() {
		defer wg.Done()
		body, err := crawler.fetchTextURL(ctx, siteBase+"/")
		if err != nil {
			return
		}
		homepageBody = body
		var inner sync.WaitGroup
		for _, feedURL := range discoverFeedURLs(body, siteBase) {
			inner.Add(1)
			go func(feedURL string) {
				defer inner.Done()
				collect(crawler.fetchFeedLinks(ctx, feedURL, maxRSSItems), sourceFeed)
			}(feedURL)
		}
		inner.Wait()
	}()
	wg.Wait()

	sitemapURLs = append(sitemapURLs, siteBase+"/sitemap.xml")
	var staticLinks []indexCandidate
	for _, r := range results {
		staticLinks = append(staticLinks, filterLinksByRobots(robotsBody, r.links, r.source)...)
	}
	hubLinks := filterLinksByRobots(robotsBody, parseHubLinks(homepageBody, siteBase), sourceHub)
	base := siteIndexBase{
		robotsBody:  robotsBody,
		sitemapURLs: sitemapURLs,
		staticLinks: staticLinks,
		hubLinks:    hubLinks,
	}

	out := make([]indexCandidate, 0, len(staticLinks)+len(sitemapLinks))
	out = append(out, staticLinks...)
	out = append(out, filterLinksByRobots(robotsBody, sitemapLinks, sourceSitemap)...)
	if len(out) == 0 {
		out = append(out, hubLinks...)
	}
	if crawler.indexes != nil && ctx.Err() == nil && len(out) > 0 {
		crawler.indexes.put(siteBase, base)
	}
	return out
}

// leavesRoomForIndex reports whether the host's pacing admits an index file and
// one that it names before the crawl ends. Below that a crawl finds nothing and
// takes the turn of a page.
func (crawler *Crawler) leavesRoomForIndex(ctx context.Context, siteBase string) bool {
	deadline, ok := ctx.Deadline()
	if !ok {
		return true
	}
	g := crawler.gateFor(urlHost(siteBase))
	g.mu.Lock()
	defer g.mu.Unlock()
	return time.Now().Add(2 * g.interval).Before(deadline)
}

func (crawler *Crawler) expandCachedSiteBase(ctx context.Context, base siteIndexBase, rankPhrases []string) []indexCandidate {
	var (
		wg           sync.WaitGroup
		mu           sync.Mutex
		sitemapLinks []siteIndexLink
	)
	for _, sm := range base.sitemapURLs {
		wg.Add(1)
		go func(sm string) {
			defer wg.Done()
			links := crawler.fetchSitemapLinks(ctx, sm, maxSitemapIndexDepth, rankPhrases)
			if len(links) == 0 {
				return
			}
			mu.Lock()
			sitemapLinks = append(sitemapLinks, links...)
			mu.Unlock()
		}(sm)
	}
	wg.Wait()

	out := make([]indexCandidate, 0, len(base.staticLinks)+len(sitemapLinks))
	out = append(out, base.staticLinks...)
	out = append(out, filterLinksByRobots(base.robotsBody, sitemapLinks, sourceSitemap)...)
	if len(out) == 0 {
		out = append(out, base.hubLinks...)
	}
	return out
}
