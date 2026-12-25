package page

import (
	"context"
	"errors"
	"net/url"
	"testing"

	"github.com/go-rod/rod"
	"github.com/lycaon/lycaon/internal/browser"
	"github.com/lycaon/lycaon/internal/browser/pagesession"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// A page target on this machine takes the same reviewed grant http_request takes
// for the same reach. Without one the tool refuses and names the port, so the
// model can request exactly that capability instead of quietly rendering a local
// service into the transcript.
func TestURLModeRequiresTheLoopbackConnectGrant(t *testing.T) {
	t.Parallel()
	ungranted := tools.ToolContext{}
	for _, target := range []string{
		"http://127.0.0.1:11434/api/tags",
		"http://127.0.0.2:11434/api/tags",
		"http://localhost:9200/_search",
		"http://foo.localhost:9200/_search",
		"http://SUB.LOCALHOST.:9200/_search",
		"http://0.0.0.0:9200/_search",
		"http://[::]:9200/_search",
		"http://[::ffff:0.0.0.0]:9200/_search",
		"https://127.0.0.1:8443/",
		"http://[::1]:3000/",
		"http://[::ffff:127.0.0.1]:3000/",
	} {
		err := requireLoopbackAuthority(target, ungranted)
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Code != policycode.SandboxTryLoopbackConnect {
			t.Fatalf("ungranted %s: err=%v, want SANDBOX_TRY_LOOPBACK_CONNECT", target, err)
		}
		if reject.Data["port"] == nil {
			t.Fatalf("refusal for %s must name the port", target)
		}
	}
}

// The grant is the reviewed one, ports included.
func TestLoopbackGrantCoversItsReviewedPortsOnly(t *testing.T) {
	t.Parallel()
	narrowed := tools.ToolContext{
		Local: tools.InvocationLocal{LoopbackConnectGranted: true,
			LoopbackConnectPorts: []uint16{3000}},
	}
	if err := requireLoopbackAuthority("http://127.0.0.1:3000/", narrowed); err != nil {
		t.Fatalf("reviewed port refused: %v", err)
	}
	if err := requireLoopbackAuthority("http://127.0.0.1:11434/api/tags", narrowed); err == nil {
		t.Fatal("a port outside the reviewed grant was allowed")
	}
	unnarrowed := tools.ToolContext{
		Local: tools.InvocationLocal{LoopbackConnectGranted: true},
	}
	if err := requireLoopbackAuthority("http://127.0.0.1:11434/api/tags", unnarrowed); err != nil {
		t.Fatalf("unnarrowed grant refused a local port: %v", err)
	}
}

// project_dir captures serve from disk through the session's fetch hijack and
// open no socket, so they stay quiet. A non-local URL is refused by the capture
// path itself and is not this axis's decision.
func TestNonSocketTargetsNeedNoLocalGrant(t *testing.T) {
	t.Parallel()
	for _, target := range []string{"", "   ", "https://example.com/docs", "file:///etc/passwd"} {
		if err := requireLoopbackAuthority(target, tools.ToolContext{}); err != nil {
			t.Fatalf("target %q must not need a local-network grant: %v", target, err)
		}
	}
}

func TestLoopbackPolicyMirrorsInvocationGrant(t *testing.T) {
	t.Parallel()
	allowedURL, _ := url.Parse("http://127.0.0.1:38875/qualification")
	siblingURL, _ := url.Parse("http://127.0.0.1:39999/qualification")

	narrowed := loopbackPolicy(tools.ToolContext{
		Local: tools.InvocationLocal{
			LoopbackConnectGranted: true,
			LoopbackConnectPorts:   []uint16{38875},
		},
	})
	if !narrowed.Enforced || !narrowed.AllowsURL(allowedURL) || narrowed.AllowsURL(siblingURL) {
		t.Fatalf("narrowed loopbackPolicy mismatch: %+v", narrowed)
	}

	ungranted := loopbackPolicy(tools.ToolContext{})
	if !ungranted.Enforced || ungranted.AllowsURL(allowedURL) {
		t.Fatalf("ungranted loopbackPolicy must enforce deny: %+v", ungranted)
	}

	unnarrowed := loopbackPolicy(tools.ToolContext{
		Local: tools.InvocationLocal{LoopbackConnectGranted: true},
	})
	if !unnarrowed.Enforced || !unnarrowed.AllowsURL(siblingURL) {
		t.Fatalf("unnarrowed loopbackPolicy must allow loopback: %+v", unnarrowed)
	}
}

func TestHeldPageActAndSnapshotRefreshLoopbackPolicy(t *testing.T) {
	t.Parallel()
	pages := pagesession.NewRegistry(pagesession.Config{})
	held := &browser.HeldPage{
		Page:  &rod.Page{},
		Mount: &browser.CaptureFetch{},
	}
	t.Cleanup(func() {
		held.Page = nil
		pages.Close(context.Background())
	})
	held.SetLoopbackPolicy(browser.NewLoopbackPolicy(true, nil))
	entry, err := pages.Open(context.Background(), "sess-1", held)
	if err != nil {
		t.Fatalf("pages.Open: %v", err)
	}

	allowedURL, _ := url.Parse("http://127.0.0.1:38875/qualification")
	siblingURL, _ := url.Parse("http://127.0.0.1:39999/qualification")
	if !held.LoopbackPolicy().AllowsURL(siblingURL) {
		t.Fatal("initial unnarrowed policy should allow sibling port before narrowing")
	}

	// page_act with a narrowed grant must immediately override the broader grant from page_open.
	act := ActHandler(pages, nil)
	_, _ = act(context.Background(), map[string]any{
		"id":      entry.ID,
		"actions": []any{map[string]any{"kind": "invalid_noop"}},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
		Local: tools.InvocationLocal{
			LoopbackConnectGranted: true,
			LoopbackConnectPorts:   []uint16{38875},
		},
	})
	if !held.LoopbackPolicy().AllowsURL(allowedURL) || held.LoopbackPolicy().AllowsURL(siblingURL) {
		t.Fatalf("ActHandler did not refresh held page loopback policy: %+v", held.LoopbackPolicy())
	}

	// page_snapshot with no grant must immediately revoke loopback reach.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	snap := SnapshotHandler(pages, nil)
	_, _ = snap(canceledCtx, map[string]any{
		"id": entry.ID,
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-1"},
	})
	if held.LoopbackPolicy().AllowsURL(allowedURL) {
		t.Fatalf("SnapshotHandler did not refresh held page loopback policy: %+v", held.LoopbackPolicy())
	}
}

func TestHeldPageMeasureReopenAndCloseRefreshLoopbackPolicy(t *testing.T) {
	t.Parallel()
	const targetURL = "http://127.0.0.1:38875/qualification"
	pages := pagesession.NewRegistry(pagesession.Config{})
	held := &browser.HeldPage{
		Page:      &rod.Page{},
		Mount:     &browser.CaptureFetch{},
		TargetURL: targetURL,
	}
	t.Cleanup(func() {
		held.Page = nil
		pages.Close(context.Background())
	})
	held.SetLoopbackPolicy(browser.NewLoopbackPolicy(true, nil))
	entry, err := pages.Open(context.Background(), "sess-2", held)
	if err != nil {
		t.Fatalf("pages.Open: %v", err)
	}

	allowedURL, _ := url.Parse(targetURL)
	siblingURL, _ := url.Parse("http://127.0.0.1:39999/qualification")
	narrowedTctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-2"},
		Local: tools.InvocationLocal{
			LoopbackConnectGranted: true,
			LoopbackConnectPorts:   []uint16{38875},
		},
	}
	ungrantedTctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "sess-2"},
	}

	// measurePage on a held page refreshes the loopback policy before MeasureHeld.
	_, _ = measurePage(context.Background(), nil, pages, nil, measurePageArgs{ID: entry.ID}, narrowedTctx)
	if !held.LoopbackPolicy().AllowsURL(allowedURL) || held.LoopbackPolicy().AllowsURL(siblingURL) {
		t.Fatalf("measurePage did not refresh held page loopback policy: %+v", held.LoopbackPolicy())
	}

	// reopenHeld refreshes the loopback policy before Reload.
	_, _ = reopenHeld(context.Background(), pages, ungrantedTctx, pageOpenArgs{URL: targetURL}, 0, 0)
	if held.LoopbackPolicy().AllowsURL(allowedURL) {
		t.Fatalf("reopenHeld did not refresh held page loopback policy: %+v", held.LoopbackPolicy())
	}

	// CloseHandler refreshes the loopback policy before optional closing Snapshot.
	closeHandler := CloseHandler(pages, nil)
	_, _ = closeHandler(context.Background(), map[string]any{
		"id":       entry.ID,
		"snapshot": true,
	}, narrowedTctx)
	if !held.LoopbackPolicy().AllowsURL(allowedURL) || held.LoopbackPolicy().AllowsURL(siblingURL) {
		t.Fatalf("CloseHandler did not refresh held page loopback policy: %+v", held.LoopbackPolicy())
	}
}
