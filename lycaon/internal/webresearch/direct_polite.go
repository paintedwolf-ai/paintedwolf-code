package webresearch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Crawl controls bound concurrency, pace starts, and honor host signals.
const (
	politeHostMaxInFlight = 2
	// politeMaxCrawlDelay bounds declared crawl delays.
	politeMaxCrawlDelay = 10 * time.Second
	// Busy cooldowns are bounded when Retry-After is absent or excessive.
	politeCooldownBusy = 30 * time.Second
	politeCooldownMax  = 15 * time.Minute
	// Repeated forbidden responses pause the host.
	politeForbiddenStrikes  = 2
	politeCooldownForbidden = 15 * time.Minute
	politeMaxHosts          = 512
)

var errHostCoolingDown = errors.New("host cooling down after rate-limit or block")
var errRobotsBlocked = errors.New("blocked by robots.txt")
var errHostBusy = errors.New("host's pacing leaves no request before the deadline")

func (crawler *Crawler) gateFor(host string) *hostGate {
	crawler.gatesMu.Lock()
	defer crawler.gatesMu.Unlock()
	return crawler.gateForLocked(host)
}

func (crawler *Crawler) gateForLocked(host string) *hostGate {
	host = strings.ToLower(strings.TrimSpace(host))
	g, ok := crawler.gates[host]
	if !ok {
		if len(crawler.gates) >= politeMaxHosts {
			oldestKey, oldestAt := "", time.Time{}
			for k, e := range crawler.gates {
				if e.users != 0 {
					continue
				}
				if oldestKey == "" || e.touched.Before(oldestAt) {
					oldestKey, oldestAt = k, e.touched
				}
			}
			delete(crawler.gates, oldestKey)
		}
		g = &hostGate{
			turnLine:      turnLine{interval: crawler.interval},
			running:       make(map[*searchStats]int),
			readingRobots: make(chan struct{}, 1),
		}
		crawler.gates[host] = g
	}
	g.touched = time.Now()
	return g
}

// Active requests keep the same gate through pacing and response recording.
func (crawler *Crawler) retainGate(host string) (*hostGate, func()) {
	crawler.gatesMu.Lock()
	gate := crawler.gateForLocked(host)
	gate.users++
	crawler.gatesMu.Unlock()
	return gate, sync.OnceFunc(func() {
		crawler.gatesMu.Lock()
		gate.users--
		if gate.users == 0 && len(crawler.gates) > politeMaxHosts {
			delete(crawler.gates, strings.ToLower(strings.TrimSpace(host)))
		}
		crawler.gatesMu.Unlock()
	})
}

// politeRecord folds a response status into the host's gate: rate-limit and
// block responses start a cooldown, success clears forbidden strikes.
func (crawler *Crawler) politeRecord(host string, status int, retryAfter string) {
	g := crawler.gateFor(host)
	g.mu.Lock()
	defer g.mu.Unlock()
	defer g.recheckLocked()
	switch {
	case status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable:
		cool := parseRetryAfter(retryAfter)
		if cool <= 0 {
			cool = politeCooldownBusy
		}
		if cool > politeCooldownMax {
			cool = politeCooldownMax
		}
		g.coolUntil = time.Now().Add(cool)
	case status == http.StatusForbidden:
		g.strikes403++
		if g.strikes403 >= politeForbiddenStrikes {
			g.coolUntil = time.Now().Add(politeCooldownForbidden)
		}
	case status >= 200 && status < 400:
		g.strikes403 = 0
	}
}

func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if at, err := http.ParseTime(v); err == nil {
		return time.Until(at)
	}
	return 0
}

// politeSetCrawlDelay applies a robots-declared Crawl-delay to the host's
// pacing interval — never below the default, capped at politeMaxCrawlDelay.
func (crawler *Crawler) politeSetCrawlDelay(host string, d time.Duration) {
	if d <= 0 {
		return
	}
	if d > politeMaxCrawlDelay {
		d = politeMaxCrawlDelay
	}
	g := crawler.gateFor(host)
	g.mu.Lock()
	if d > g.interval {
		g.interval = d
		g.recheckLocked()
	}
	g.mu.Unlock()
}

func (crawler *Crawler) storeRobotsBody(host, body string) {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return
	}
	crawler.robots.put(host, body)
}

func (crawler *Crawler) cachedRobotsBody(host string) (string, bool) {
	return crawler.robots.get(strings.ToLower(strings.TrimSpace(host)))
}

// robotsFor returns the robots.txt of the page's host. One caller fetches it
// and the others wait for that answer, so a host is asked once. A host without
// one allows everything. A fetch without an answer, and an answer that only
// reports trouble, say nothing about the rules: they are an error for their
// caller and are not remembered.
func (crawler *Crawler) robotsFor(ctx context.Context, pageURL string) (string, error) {
	host := strings.ToLower(urlHost(pageURL))
	if body, ok := crawler.cachedRobotsBody(host); ok {
		return body, nil
	}
	start := time.Now()
	defer func() { statsFrom(ctx).addRobotsFetch(time.Since(start)) }()
	gate, drop := crawler.retainGate(host)
	defer drop()
	select {
	case gate.readingRobots <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-gate.readingRobots }()
	if body, ok := crawler.cachedRobotsBody(host); ok {
		return body, nil
	}
	body, status, err := crawler.fetchIndexBody(ctx, normalizeSiteBase(pageURL)+"/robots.txt", turnForPage)
	if err != nil {
		return "", err
	}
	switch {
	case status >= 200 && status < 300:
	case robotsAbsent(status):
		body = ""
	default:
		return "", fmt.Errorf("robots.txt of %s: status %d", host, status)
	}
	crawler.storeRobotsBody(host, body)
	crawler.politeSetCrawlDelay(host, robotsCrawlDelay(body))
	return body, nil
}

// robotsAbsent reports a status that says a host offers no robots.txt (RFC
// 9309, section 2.3.1.3). A timeout or a request to slow down is no such answer.
func robotsAbsent(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status >= 400 && status < 500
}

// politeGuardedGet reads a page under its host's robots.txt, or an index file,
// which robots.txt does not cover.
func (crawler *Crawler) politeGuardedGet(ctx context.Context, u *url.URL, accept string, limit int64, turn turnKind, checkRobots bool) (*http.Response, string, error) {
	beforeHop := func(ctx context.Context, hopURL *url.URL) (func(), error) {
		if checkRobots {
			robots, err := crawler.robotsFor(ctx, hopURL.String())
			if err != nil {
				return nil, err
			}
			if !urlAllowedByRobots(robots, hopURL.String()) {
				return nil, errRobotsBlocked
			}
		}
		return crawler.politeAcquire(ctx, hopURL.Host, turn)
	}
	recordHop := func(hopURL *url.URL, resp *http.Response) {
		crawler.politeRecord(hopURL.Host, resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	return crawler.guardedGetWithHopPolicy(ctx, u, accept, limit, beforeHop, recordHop)
}
