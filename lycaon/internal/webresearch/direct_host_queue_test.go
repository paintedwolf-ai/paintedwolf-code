package webresearch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/testutil"
)

const pacedHost = "https://paced.example"

// pacedSite answers as a host whose robots.txt is robots.
func pacedSite(robots string, asked func(path string)) Exchange {
	return func(ctx context.Context, request outboundhttp.Request) (outboundhttp.Response, error) {
		path := strings.TrimPrefix(request.URL, pacedHost)
		if asked != nil {
			asked(path)
		}
		if err := ctx.Err(); err != nil {
			return outboundhttp.Response{}, err
		}
		body := "<html><body><p>widget frobnicator data</p></body></html>"
		if path == "/robots.txt" {
			body = robots
		}
		return outboundhttp.Response{Status: http.StatusOK, FinalURL: request.URL, ContentType: "text/html", Body: []byte(body)}, nil
	}
}

func probePages(ctx context.Context, crawler *Crawler, count int) []pageProbe {
	probes := make([]pageProbe, count)
	var wg sync.WaitGroup
	for i := range probes {
		wg.Go(func() { probes[i] = crawler.fetchPageProbe(ctx, fmt.Sprintf("%s/page-%d", pacedHost, i)) })
	}
	wg.Wait()
	return probes
}

// Pages of one host share one reading of its robots.txt, so a delay asked of
// another crawler costs them nothing.
func TestPagesOfOneHostShareItsRobots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var robots atomic.Int32
		crawler := NewCrawler(pacedSite("User-agent: *\nDisallow: /w/\n\nUser-agent: OtherBot\nCrawl-delay: 5\n", func(path string) {
			if path == "/robots.txt" {
				robots.Add(1)
			}
		}))
		for i, probe := range probePages(t.Context(), crawler, 5) {
			if !probe.live {
				t.Errorf("page %d was not read: %+v", i, probe)
			}
		}
		if robots.Load() != 1 {
			t.Errorf("robots.txt was asked for %d times, want once", robots.Load())
		}
	})
}

// A request whose turn comes after its deadline is refused when it asks, not
// when the deadline passes.
func TestHostRefusesAtOnceWhatItCannotStartInTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crawler := NewCrawler(pacedSite("User-agent: *\nCrawl-delay: 10\n", nil))
		_, err := crawler.robotsFor(t.Context(), pacedHost+"/")
		testutil.FailErr(t, "read robots.txt", err)
		if probe := probePages(t.Context(), crawler, 1)[0]; !probe.live {
			t.Errorf("the first page was not read: %+v", probe)
		}
		start := time.Now()
		for i, probe := range probePages(t.Context(), crawler, 3) {
			if probe.live || !probe.unasked || !probe.inconclusive {
				t.Errorf("page %d = %+v, want one that the host's pacing left unasked", i, probe)
			}
		}
		if links := crawler.discoverSiteIndexes(t.Context(), pacedHost, nil); len(links) != 0 {
			t.Errorf("crawl found %v", links)
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("waited %v for requests that could not start", waited)
		}
		time.Sleep(politeMaxCrawlDelay)
		if probe := probePages(t.Context(), crawler, 1)[0]; !probe.live {
			t.Errorf("a page whose turn has come was not read: %+v", probe)
		}
	})
}

// A page goes before index files that wait for the same host, and an index
// request that it pushes past its deadline is refused then.
func TestPagesGoBeforeIndexFiles(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crawler := NewCrawler(nil)
		crawler.interval = time.Second
		release, err := crawler.politeAcquire(t.Context(), "paced.example", turnForIndex)
		testutil.FailErr(t, "first start", err)
		release()
		var mu sync.Mutex
		var order []string
		var wg sync.WaitGroup
		start := func(ctx context.Context, name string, kind turnKind) {
			wg.Go(func() {
				release, err := crawler.politeAcquire(ctx, "paced.example", kind)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					order = append(order, name+" refused: "+err.Error())
					return
				}
				order = append(order, name)
				release()
			})
			synctest.Wait()
		}
		short, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()
		start(short, "short index", turnForIndex)
		start(t.Context(), "index", turnForIndex)
		start(t.Context(), "page", turnForPage)
		wg.Wait()
		want := []string{"short index refused: " + errHostBusy.Error(), "page", "index"}
		if !slices.Equal(order, want) {
			t.Errorf("order = %v, want %v", order, want)
		}
	})
}

// A robots.txt that was not read says nothing about the host's rules.
func TestUnreadRobotsIsNotRemembered(t *testing.T) {
	failed := errors.New("connection reset")
	answer := failed
	site := pacedSite("User-agent: *\nDisallow: /\n", nil)
	crawler := NewCrawler(func(ctx context.Context, request outboundhttp.Request) (outboundhttp.Response, error) {
		if answer != nil {
			return outboundhttp.Response{}, answer
		}
		return site(ctx, request)
	})
	crawler.interval = 0
	if probe := crawler.fetchPageProbe(t.Context(), pacedHost+"/page"); probe.live || probe.unasked || !probe.inconclusive {
		t.Errorf("without robots.txt = %+v, want an inconclusive page", probe)
	}
	answer = nil
	if probe := crawler.fetchPageProbe(t.Context(), pacedHost+"/page"); probe.live || !probe.unasked || probe.inconclusive {
		t.Errorf("with robots.txt = %+v, want a page that it keeps unread", probe)
	}
}

// What the provider said about a page stands in while its host is paced.
func TestPacedPageKeepsTheProvidersSnippet(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crawler := NewCrawler(pacedSite("User-agent: *\nCrawl-delay: 10\n", nil))
		if probe := probePages(t.Context(), crawler, 1)[0]; !probe.live {
			t.Errorf("the first page was not read: %+v", probe)
		}
		scorer := newQueryScorer("widget frobnicator", nil, false, Period{})
		picks := []indexCandidate{{
			URL: pacedHost + "/widgets", Title: "Widget frobnicator", Source: sourceProviderSeed,
			APISnippet: "How a widget frobnicator works.", APIProviderID: "provider",
		}}
		start := time.Now()
		hits, _, dead := crawler.verifyHits(t.Context(), picks, scorer, 3, 0)
		if len(hits) != 1 || hits[0].URL != picks[0].URL || len(dead) != 0 {
			t.Errorf("hits = %+v dead = %v, want the provider's result", hits, dead)
		}
		if waited := time.Since(start); waited != 0 {
			t.Errorf("waited %v for a page whose turn was too late", waited)
		}
	})
}

// Only an answer that a host has no robots.txt allows everything.
func TestRobotsTroubleIsNoPermission(t *testing.T) {
	for status, allowed := range map[int]bool{
		http.StatusNotFound: true, http.StatusGone: true, http.StatusForbidden: true,
		http.StatusTooManyRequests: false, http.StatusInternalServerError: false, http.StatusServiceUnavailable: false,
	} {
		crawler := NewCrawler(func(_ context.Context, request outboundhttp.Request) (outboundhttp.Response, error) {
			return outboundhttp.Response{Status: status, FinalURL: request.URL, Body: []byte("User-agent: *\nDisallow: /\n")}, nil
		})
		crawler.interval = 0
		_, err := crawler.robotsFor(t.Context(), pacedHost+"/page")
		_, remembered := crawler.cachedRobotsBody("paced.example")
		if (err == nil) != allowed || remembered != allowed {
			t.Errorf("status %d: err = %v, remembered = %v, want allowed = %v", status, err, remembered, allowed)
		}
	}
}
