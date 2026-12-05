package browser

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/egress"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIsLocalTargetHostCoversSubdomainsAndWildcards(t *testing.T) {
	t.Parallel()
	localHosts := []string{
		"localhost",
		"LOCALHOST",
		"localhost.",
		"foo.localhost",
		"a.b.localhost",
		"SUB.LOCALHOST.",
		"127.0.0.1",
		"127.0.0.2",
		"0.0.0.0",
		"::1",
		"[::1]",
		"::",
		"[::]",
		"::ffff:127.0.0.1",
		"[::ffff:127.0.0.1]",
		"::ffff:0.0.0.0",
		"[::ffff:0.0.0.0]",
	}
	for _, h := range localHosts {
		if !egress.LocalTargetHost(h) {
			t.Fatalf("expected egress.LocalTargetHost(%q) = true", h)
		}
	}
	remoteHosts := []string{
		"",
		"example.com",
		"notlocalhost",
		"localhost.example.com",
		"192.168.1.1",
		"10.0.0.1",
		"8.8.8.8",
	}
	for _, h := range remoteHosts {
		if egress.LocalTargetHost(h) {
			t.Fatalf("expected egress.LocalTargetHost(%q) = false", h)
		}
	}
}

func TestLoopbackPolicyAllowsURL(t *testing.T) {
	t.Parallel()
	narrowed := NewLoopbackPolicy(true, []uint16{38875})
	allowed := []string{
		"http://127.0.0.1:38875/qualification",
		"http://localhost:38875/asset.png",
		"http://foo.localhost:38875/asset.png",
		"http://[::1]:38875/api",
		"ws://127.0.0.1:38875/ws",
		"https://example.com/public",
	}
	for _, raw := range allowed {
		u, err := url.Parse(raw)
		testutil.FailErr(t, "parse "+raw, err)
		if !narrowed.AllowsURL(u) {
			t.Fatalf("narrowed policy unexpectedly blocked %s", raw)
		}
	}
	blocked := []string{
		"http://127.0.0.1:39999/qualification",
		"http://127.0.0.2:39999/qualification",
		"http://localhost:39999/qualification",
		"http://foo.localhost:39999/qualification",
		"http://a.b.localhost:39999/qualification",
		"http://SUB.LOCALHOST.:39999/qualification",
		"http://0.0.0.0:39999/qualification",
		"http://[::]:39999/qualification",
		"http://[::ffff:0.0.0.0]:39999/qualification",
		"http://[::1]:39999/qualification",
		"http://[::ffff:127.0.0.1]:39999/qualification",
		"ws://127.0.0.1:39999/ws",
		"wss://foo.localhost:39999/ws",
		"http://127.0.0.1/default-port-80",
		"https://127.0.0.1/default-port-443",
		"ftp://127.0.0.1/file",
	}
	for _, raw := range blocked {
		u, err := url.Parse(raw)
		testutil.FailErr(t, "parse "+raw, err)
		if narrowed.AllowsURL(u) {
			t.Fatalf("narrowed policy unexpectedly allowed unapproved loopback URL %s", raw)
		}
	}

	unnarrowed := NewLoopbackPolicy(true, nil)
	for _, raw := range []string{"http://127.0.0.1:39999/ok", "ws://localhost:11434/ws", "http://foo.localhost:39999/ok"} {
		u, err := url.Parse(raw)
		testutil.FailErr(t, "parse "+raw, err)
		if !unnarrowed.AllowsURL(u) {
			t.Fatalf("unnarrowed grant unexpectedly blocked %s", raw)
		}
	}

	ungranted := NewLoopbackPolicy(false, nil)
	for _, raw := range []string{
		"http://127.0.0.1:38875/",
		"http://localhost/",
		"http://foo.localhost:38875/",
		"http://0.0.0.0:38875/",
		"http://[::]:38875/",
		"ws://[::1]:8080/",
	} {
		u, err := url.Parse(raw)
		testutil.FailErr(t, "parse "+raw, err)
		if ungranted.AllowsURL(u) {
			t.Fatalf("ungranted policy unexpectedly allowed %s", raw)
		}
	}

	var unenforced LoopbackPolicy
	u, err := url.Parse("http://127.0.0.1:39999/")
	testutil.FailErr(t, "parse unenforced", err)
	if !unenforced.AllowsURL(u) {
		t.Fatal("default unenforced policy must preserve direct-caller pass-through")
	}
}

func TestCaptureFetchDecideEnforcesNarrowedLoopbackPortScope(t *testing.T) {
	t.Parallel()
	m := &CaptureFetch{
		routes:   newRouteTable(nil),
		loopback: NewLoopbackPolicy(true, []uint16{38875}),
	}

	if ans := m.decide(http.MethodGet, "http://127.0.0.1:38875/qualification"); !ans.pass || ans.fail != "" {
		t.Fatalf("approved loopback port was not passed: %+v", ans)
	}
	for _, unapproved := range []string{
		"http://127.0.0.1:39999/qualification",
		"http://127.0.0.2:39999/qualification",
		"http://localhost:39999/subresource.png",
		"http://foo.localhost:39999/subresource.png",
		"http://SUB.LOCALHOST.:39999/subresource.png",
		"http://0.0.0.0:39999/subresource.png",
		"http://[::]:39999/subresource.png",
		"http://[::ffff:0.0.0.0]:39999/subresource.png",
		"http://[::1]:39999/api",
		"http://[::ffff:127.0.0.1]:39999/api",
		"ws://127.0.0.1:39999/socket",
	} {
		ans := m.decide(http.MethodGet, unapproved)
		if ans.pass || ans.fail != proto.NetworkErrorReasonBlockedByClient {
			t.Fatalf("unapproved sibling loopback %s = %+v, want BlockedByClient", unapproved, ans)
		}
	}

	// Updating the policy (e.g. on held-page Reload / Act / Snapshot) takes effect immediately.
	m.SetLoopbackPolicy(NewLoopbackPolicy(true, []uint16{39999}))
	if ans := m.decide(http.MethodGet, "http://127.0.0.1:39999/qualification"); !ans.pass {
		t.Fatalf("newly approved port after SetLoopbackPolicy was not passed: %+v", ans)
	}
	if ans := m.decide(http.MethodGet, "http://127.0.0.1:38875/qualification"); ans.fail != proto.NetworkErrorReasonBlockedByClient {
		t.Fatalf("previously approved port after narrowing was not blocked: %+v", ans)
	}
}

func TestCaptureFetchDecideFailsClosedOnUnparseableURLWhenEnforced(t *testing.T) {
	t.Parallel()
	enforced := &CaptureFetch{
		routes:   newRouteTable(nil),
		loopback: NewLoopbackPolicy(true, []uint16{38875}),
	}
	for _, malformed := range []string{"://missing-scheme", "http://[::1]:notaport/"} {
		ans := enforced.decide(http.MethodGet, malformed)
		if ans.pass || ans.fail != proto.NetworkErrorReasonBlockedByClient {
			t.Fatalf("enforced malformed URL %q = %+v, want BlockedByClient", malformed, ans)
		}
	}
	unenforced := &CaptureFetch{routes: newRouteTable(nil)}
	if ans := unenforced.decide(http.MethodGet, "://missing-scheme"); !ans.pass {
		t.Fatalf("unenforced malformed URL = %+v, want pass", ans)
	}
}

func TestCaptureFetchDecideBlocksLoopbackFromStaticProjectDirWithoutGrant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	testutil.FailErr(t, "write fixture.html", os.WriteFile(filepath.Join(dir, "fixture.html"), []byte("<h1>ok</h1>"), 0o644))
	m := &CaptureFetch{
		Root:     dir,
		Origin:   StaticOrigin,
		routes:   newRouteTable([]RouteRule{{URL: "/mocked", Body: "ok", ContentType: "text/plain"}}),
		loopback: NewLoopbackPolicy(false, nil),
	}

	if ans := m.decide(http.MethodGet, StaticOrigin+"fixture.html"); ans.status != http.StatusOK {
		t.Fatalf("static project file failed: %+v", ans)
	}
	if ans := m.decide(http.MethodGet, "http://127.0.0.1:38875/mocked"); ans.status != http.StatusOK {
		t.Fatalf("route fixture should still match without network access: %+v", ans)
	}
	if ans := m.decide(http.MethodGet, "http://127.0.0.1:38875/fixture.html"); ans.pass || ans.fail != proto.NetworkErrorReasonBlockedByClient {
		t.Fatalf("ungranted loopback request from static page must fail closed, got %+v", ans)
	}
}

func TestLoopbackProxyEnforcesPortScopeForHTTPConnectAndBlocksExternalEgress(t *testing.T) {
	t.Parallel()
	var allowedHits, siblingHits atomic.Int32
	allowedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowedHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("allowed-ok"))
	}))
	defer allowedSrv.Close()
	siblingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siblingHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("sibling-secret"))
	}))
	defer siblingSrv.Close()

	allowedPort := serverPort(t, allowedSrv.URL)
	siblingPort := serverPort(t, siblingSrv.URL)

	proxy, err := startLoopbackProxy(t.Context(), NewLoopbackPolicy(true, []uint16{allowedPort}))
	testutil.FailErr(t, "startLoopbackProxy", err)
	defer func() { _ = proxy.Close() }()

	proxyURL, err := url.Parse(proxy.Addr())
	testutil.FailErr(t, "parse proxy addr", err)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	// 1. Approved port HTTP GET succeeds (including via *.localhost).
	for _, target := range []string{
		allowedSrv.URL + "/qualification",
		fmt.Sprintf("http://foo.localhost:%d/qualification", allowedPort),
	} {
		resp, err := client.Get(target)
		testutil.FailErr(t, "GET "+target, err)
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "allowed-ok" {
			t.Fatalf("approved GET %s = %d %q, want 200 allowed-ok", target, resp.StatusCode, string(body))
		}
	}

	// 2. Unapproved sibling port HTTP GET is rejected (403) across IP, *.localhost, and wildcard forms.
	for _, blocked := range []string{
		siblingSrv.URL + "/qualification",
		fmt.Sprintf("http://foo.localhost:%d/qualification", siblingPort),
		fmt.Sprintf("http://SUB.LOCALHOST.:%d/qualification", siblingPort),
		fmt.Sprintf("http://0.0.0.0:%d/qualification", siblingPort),
	} {
		resp, err := client.Get(blocked)
		testutil.FailErr(t, "blocked GET "+blocked, err)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("unapproved GET %s = %d, want 403", blocked, resp.StatusCode)
		}
	}

	// 3. External non-local host is ALWAYS rejected (403) so proxy cannot bypass NetworkDeny.
	resp, err := client.Get("http://example.com/")
	testutil.FailErr(t, "external GET", err)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("external GET = %d, want 403", resp.StatusCode)
	}

	// 4. CONNECT tunnel (used by Chromium for ws://, wss://, https://, Workers, OOPIFs):
	//    - Unapproved sibling port -> 403 Forbidden (zero connections to siblingSrv)
	//    - External host -> 403 Forbidden
	//    - Approved port -> 200 Connection Established
	if status := sendConnect(t, proxy.ln.Addr().String(), fmt.Sprintf("127.0.0.1:%d", siblingPort)); status != http.StatusForbidden {
		t.Fatalf("CONNECT unapproved sibling = %d, want 403", status)
	}
	if status := sendConnect(t, proxy.ln.Addr().String(), fmt.Sprintf("foo.localhost:%d", siblingPort)); status != http.StatusForbidden {
		t.Fatalf("CONNECT unapproved foo.localhost = %d, want 403", status)
	}
	if status := sendConnect(t, proxy.ln.Addr().String(), "example.com:443"); status != http.StatusForbidden {
		t.Fatalf("CONNECT external host = %d, want 403", status)
	}
	if status := sendConnect(t, proxy.ln.Addr().String(), fmt.Sprintf("127.0.0.1:%d", allowedPort)); status != http.StatusOK {
		t.Fatalf("CONNECT approved port = %d, want 200", status)
	}

	if siblingHits.Load() != 0 {
		t.Fatalf("unapproved sibling server received %d requests, want 0", siblingHits.Load())
	}
	if allowedHits.Load() < 2 {
		t.Fatalf("approved server received %d requests, want >= 2", allowedHits.Load())
	}

	// 5. HeldPage.SetLoopbackPolicy dynamically updates both Mount and proxy.
	held := &HeldPage{
		Mount: &CaptureFetch{routes: newRouteTable(nil), loopback: NewLoopbackPolicy(true, []uint16{allowedPort})},
		proxy: proxy,
	}
	held.SetLoopbackPolicy(NewLoopbackPolicy(false, nil))
	resp, err = client.Get(allowedSrv.URL + "/after-revoke")
	testutil.FailErr(t, "GET after revoke", err)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET after SetLoopbackPolicy revoke = %d, want 403", resp.StatusCode)
	}
	if ans := held.Mount.decide(http.MethodGet, allowedSrv.URL+"/after-revoke"); ans.fail != proto.NetworkErrorReasonBlockedByClient {
		t.Fatalf("Mount.decide after SetLoopbackPolicy revoke = %+v, want BlockedByClient", ans)
	}
}

func TestLoopbackProxyRejectsSelfTargetEvenUnderUnnarrowedGrant(t *testing.T) {
	t.Parallel()
	proxy, err := startLoopbackProxy(t.Context(), NewLoopbackPolicy(true, nil))
	testutil.FailErr(t, "startLoopbackProxy", err)
	defer func() { _ = proxy.Close() }()

	proxyURL, err := url.Parse(proxy.Addr())
	testutil.FailErr(t, "parse proxy addr", err)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	resp, err := client.Get(proxy.Addr() + "/self")
	testutil.FailErr(t, "GET proxy self", err)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("GET proxy self = %d, want 403", resp.StatusCode)
	}

	if status := sendConnect(t, proxy.ln.Addr().String(), proxy.ln.Addr().String()); status != http.StatusForbidden {
		t.Fatalf("CONNECT proxy self = %d, want 403", status)
	}
}

func serverPort(t *testing.T, rawURL string) uint16 {
	t.Helper()
	u, err := url.Parse(rawURL)
	testutil.FailErr(t, "parse server URL", err)
	p, err := strconv.ParseUint(u.Port(), 10, 16)
	testutil.FailErr(t, "parse server port", err)
	return uint16(p)
}

func sendConnect(t *testing.T, proxyAddr, authority string) int {
	t.Helper()
	conn, err := net.Dial("tcp", proxyAddr)
	testutil.FailErr(t, "dial proxy", err)
	defer func() { _ = conn.Close() }()
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", authority, authority)
	testutil.FailErr(t, "write CONNECT", err)
	line, err := bufio.NewReader(conn).ReadString('\n')
	testutil.FailErr(t, "read CONNECT status", err)
	parts := strings.Fields(line)
	if len(parts) < 2 {
		t.Fatalf("malformed CONNECT response line: %q", line)
	}
	code, err := strconv.Atoi(parts[1])
	testutil.FailErr(t, "parse CONNECT status code", err)
	return code
}
