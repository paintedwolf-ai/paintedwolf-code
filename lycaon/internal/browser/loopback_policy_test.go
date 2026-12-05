package browser

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-rod/rod/lib/proto"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLoopbackPolicyAllowsURL(t *testing.T) {
	t.Parallel()
	narrowed := NewLoopbackPolicy(true, []uint16{38875})
	allowed := []string{
		"http://127.0.0.1:38875/qualification",
		"http://localhost:38875/asset.png",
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
		"http://localhost:39999/qualification",
		"http://[::1]:39999/qualification",
		"ws://127.0.0.1:39999/ws",
		"wss://localhost:39999/ws",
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
	for _, raw := range []string{"http://127.0.0.1:39999/ok", "ws://localhost:11434/ws"} {
		u, err := url.Parse(raw)
		testutil.FailErr(t, "parse "+raw, err)
		if !unnarrowed.AllowsURL(u) {
			t.Fatalf("unnarrowed grant unexpectedly blocked %s", raw)
		}
	}

	ungranted := NewLoopbackPolicy(false, nil)
	for _, raw := range []string{"http://127.0.0.1:38875/", "http://localhost/", "ws://[::1]:8080/"} {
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
		"http://localhost:39999/subresource.png",
		"http://[::1]:39999/api",
		"ws://127.0.0.1:39999/socket",
	} {
		ans := m.decide(http.MethodGet, unapproved)
		if ans.pass || ans.fail != proto.NetworkErrorReasonBlockedByClient {
			t.Fatalf("unapproved sibling loopback %s = %+v, want BlockedByClient", unapproved, ans)
		}
	}

	// Updating the policy (e.g. on held-page Reload) takes effect immediately.
	m.SetLoopbackPolicy(NewLoopbackPolicy(true, []uint16{39999}))
	if ans := m.decide(http.MethodGet, "http://127.0.0.1:39999/qualification"); !ans.pass {
		t.Fatalf("newly approved port after SetLoopbackPolicy was not passed: %+v", ans)
	}
	if ans := m.decide(http.MethodGet, "http://127.0.0.1:38875/qualification"); ans.fail != proto.NetworkErrorReasonBlockedByClient {
		t.Fatalf("previously approved port after narrowing was not blocked: %+v", ans)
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
