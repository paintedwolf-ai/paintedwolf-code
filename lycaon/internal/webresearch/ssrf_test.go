package webresearch

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIPPublic(t *testing.T) {
	cases := []struct {
		ip   string
		want bool
	}{
		{"8.8.8.8", true},
		{"2606:4700:4700::1111", true},
		{"127.0.0.1", false},
		{"10.0.0.1", false},
		{"192.168.1.1", false},
		{"172.16.0.1", false},
		{"169.254.169.254", false}, // cloud metadata
		{"100.64.0.1", false},      // CGNAT
		{"0.0.0.0", false},
		{"::1", false},
		{"fc00::1", false},          // IPv6 ULA
		{"fe80::1", false},          // IPv6 link-local
		{"::ffff:127.0.0.1", false}, // IPv4-mapped loopback
		{"::ffff:10.0.0.1", false},  // IPv4-mapped private
		{"fec0::1", false},          // site-local
		{"2001::1", false},          // Teredo
		{"100::1", false},           // discard-only
		{"64:ff9b::7f00:1", false},  // NAT64 embedding 127.0.0.1
		{"64:ff9b::a00:1", false},   // NAT64 embedding 10.0.0.1
		{"64:ff9b::808:808", true},  // NAT64 embedding 8.8.8.8 (DNS64)
		{"2002:7f00:1::", false},    // 6to4 embedding 127.0.0.1
		{"2002:808:808::", true},    // 6to4 embedding 8.8.8.8
		{"2001:db8::1", false},      // reserved documentation range
	}
	for _, c := range cases {
		addr := netip.MustParseAddr(c.ip)
		if got := egress.IPPublic(addr); got != c.want {
			t.Errorf("IPPublic(%s) = %v, want %v", c.ip, got, c.want)
		}
	}
}

// The development harness reaches its own loopback fixtures and nothing else
// that is not public.
func TestHarnessAllowsLoopbackOnly(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	if !configdir.IsHarnessChannel() {
		t.Skip("harness channel requires a development build")
	}
	for ip, want := range map[string]bool{
		"127.0.0.1":        true,
		"::1":              true,
		"::ffff:127.0.0.1": true,
		"8.8.8.8":          true,
		"10.0.0.1":         false,
		"192.168.1.1":      false,
		"169.254.169.254":  false,
		"fc00::1":          false,
	} {
		if got := ipAllowed(netip.MustParseAddr(ip)); got != want {
			t.Errorf("harness ipAllowed(%s) = %v, want %v", ip, got, want)
		}
	}
}

func TestNormalizeFetchURL(t *testing.T) {
	if _, err := normalizeFetchURL("ftp://example.com/x"); err == nil {
		t.Error("ftp scheme should be rejected")
	}
	if _, err := normalizeFetchURL("https://"); err == nil {
		t.Error("missing host should be rejected")
	}
	u, err := normalizeFetchURL("https://user:secret@example.com/path?q=1")
	if err != nil {
		t.Fatalf("valid url: %v", err)
	}
	if u.User != nil {
		t.Errorf("credentials must be stripped, got %v", u.User)
	}
	if strings.Contains(u.String(), "secret") {
		t.Errorf("normalized url leaks credentials: %s", u)
	}
}

func TestResolvePublicIPsBlocksPrivateLiteral(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "169.254.169.254", "10.0.0.1", "[::1]"} {
		h := strings.Trim(host, "[]")
		if _, err := resolvePublicIPs(context.Background(), h); err == nil {
			t.Errorf("resolvePublicIPs(%s) should be blocked", host)
		}
	}
}

func TestFetchURLBlocksLoopbackBySSRF(t *testing.T) {
	crawler := NewCrawler(nil)

	// Production policy rejects loopback outside the harness.
	srv := testHTTPServer(t, "text/plain", "should not be reachable")
	_, err := crawler.fetchURL(context.Background(), FetchOptions{URL: srv})
	if err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("expected SSRF block, got err=%v", err)
	}
}

func TestGuardedGetRevalidatesRedirectHops(t *testing.T) {
	crawler := newTestCrawler()

	// Permit loopback only, so the httptest server is reachable but a redirect
	// escaping to any non-loopback address must be blocked at the hop boundary.
	crawler.exchange = loopbackOnlyExchange

	mux := http.NewServeMux()
	mux.HandleFunc("/metadata", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	})
	mux.HandleFunc("/hop", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/final", http.StatusFound)
	})
	mux.HandleFunc("/final", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	u, err := normalizeFetchURL(srv.URL + "/metadata")
	if err != nil {
		t.Fatalf("normalize metadata url: %v", err)
	}
	//nolint:bodyclose // the assertion is that guardedGet errors before any response exists
	if _, _, err := crawler.guardedGet(context.Background(), u, researchAcceptHeader, fetchBodyByteLimit); err == nil || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("redirect to metadata address must be blocked, got err=%v", err)
	}

	u, err = normalizeFetchURL(srv.URL + "/hop")
	if err != nil {
		t.Fatalf("normalize hop url: %v", err)
	}
	resp, finalURL, err := crawler.guardedGet(context.Background(), u, researchAcceptHeader, fetchBodyByteLimit)
	if err != nil {
		t.Fatalf("same-host redirect should be followed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK || !strings.HasSuffix(finalURL, "/final") {
		t.Fatalf("expected 200 at /final, got %d at %s", resp.StatusCode, finalURL)
	}
}

// A guarded read returns the prefix its caller reads, however large the page.
func TestGuardedGetReturnsTheCallersPrefix(t *testing.T) {
	crawler := newTestCrawler()

	crawler.exchange = loopbackOnlyExchange
	page := strings.Repeat("p", fetchBodyByteLimit+1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(page))
	}))
	t.Cleanup(srv.Close)
	u, err := normalizeFetchURL(srv.URL)
	if err != nil {
		t.Fatalf("normalize: %v", err)
	}
	resp, _, err := crawler.guardedGet(context.Background(), u, researchAcceptHeader, verifyBodyByteLimit)
	if err != nil {
		t.Fatalf("a page past the fetch bound failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != page[:verifyBodyByteLimit] {
		t.Fatalf("read %d bytes, err %v; want the first %d", len(body), err, verifyBodyByteLimit)
	}
}

// A fetch's I/O bound is the caller's remaining deadline, read before the door
// waits for any approval, and never more than the default.
func TestFetchTimeoutFollowsTheCallersDeadline(t *testing.T) {
	if got := fetchTimeout(context.Background()); got != defaultFetchTimeout {
		t.Fatalf("no deadline = %v, want the default", got)
	}
	probe, cancel := context.WithTimeout(context.Background(), verifyFetchTimeout)
	defer cancel()
	if got := fetchTimeout(probe); got <= 0 || got > verifyFetchTimeout {
		t.Fatalf("a probe's deadline = %v, want at most %v", got, verifyFetchTimeout)
	}
	long, cancelLong := context.WithTimeout(context.Background(), 10*defaultFetchTimeout)
	defer cancelLong()
	if got := fetchTimeout(long); got != defaultFetchTimeout {
		t.Fatalf("a longer deadline = %v, want the default", got)
	}
	spent, cancelSpent := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelSpent()
	if got := fetchTimeout(spent); got > 0 {
		t.Fatalf("a spent deadline = %v, want none left", got)
	}
}

// All hops of a fetch share one limit. Once it is used up nothing more is sent.
func TestRedirectsShareOneFetchLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		limit   time.Duration
		perHop  time.Duration
		maxHops int
	}{
		"already passed":    {limit: -time.Second, perHop: time.Second, maxHops: 0},
		"used by one hop":   {limit: 10 * time.Second, perHop: 10 * time.Second, maxHops: 1},
		"used by some hops": {limit: 10 * time.Second, perHop: 4 * time.Second, maxHops: 3},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(tc.limit))
			defer cancel()
			crawler := newTestCrawler()
			hops, before := 0, tc.limit
			crawler.exchange = func(_ context.Context, request outboundhttp.Request) (outboundhttp.Response, error) {
				hops++
				limit, err := request.Timeout.Duration()
				if err != nil || limit > before {
					t.Fatalf("hop %d may take %v of %v: %v", hops, limit, before, err)
				}
				before -= tc.perHop
				return outboundhttp.Response{
					Status: http.StatusFound, DurationMS: tc.perHop.Milliseconds(),
					Headers: []outboundhttp.Header{{Name: "Location", Value: "/next"}},
				}, nil
			}
			u, err := normalizeFetchURL("https://example.com/")
			testutil.FailErr(t, "normalize", err)
			//nolint:bodyclose // the fetch ends before any final response exists
			_, _, err = crawler.guardedGet(ctx, u, "", fetchBodyByteLimit)
			if !errors.Is(err, context.DeadlineExceeded) || hops != tc.maxHops {
				t.Fatalf("%d hops, err %v; want %d and a passed deadline", hops, err, tc.maxHops)
			}
		})
	}
}

// fetchURL fetches and extracts readable text as the fetch tool does.
func (crawler *Crawler) fetchURL(ctx context.Context, opts FetchOptions) (FetchURLResult, error) {
	raw, err := crawler.fetchBytes(ctx, opts)
	if err != nil {
		return FetchURLResult{}, err
	}
	return fetchTextResult(raw), nil
}

func (crawler *Crawler) guardedGet(ctx context.Context, u *url.URL, accept string, limit int64) (*http.Response, string, error) {
	return crawler.guardedGetWithHopPolicy(ctx, u, accept, limit, nil, nil)
}

func resolvePublicIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	return resolveIPsWithPolicy(ctx, host, ipAllowed)
}
