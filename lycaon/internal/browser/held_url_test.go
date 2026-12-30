package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHeldPageCurrentURLFallbackAndRedirectAndNavigation(t *testing.T) {
	var nilHeld *HeldPage
	if got := nilHeld.CurrentURL(); got != "" {
		t.Fatalf("nil HeldPage.CurrentURL() = %q, want empty", got)
	}
	fallback := &HeldPage{TargetURL: "http://127.0.0.1:9000/start"}
	if got := fallback.CurrentURL(); got != fallback.TargetURL {
		t.Fatalf("CurrentURL() before live sync = %q, want %q", got, fallback.TargetURL)
	}
	if got := fallback.syncLiveURL(nil); got != "" || fallback.CurrentURL() != "" {
		t.Fatalf("failed observation retained requested address: %q", got)
	}

	if testing.Short() {
		t.Skip("live browser redirect test requires -short=false")
	}
	browsertest.SkipIfNoBrowser(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/landed", http.StatusFound)
		case "/landed":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<!doctype html><html><body><a id="go" href="/next">Next</a></body></html>`)
		case "/next":
			w.Header().Set("Content-Type", "text/html")
			_, _ = fmt.Fprint(w, `<!doctype html><html><body><p>arrived</p></body></html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	pool := newCaptureTestPool("")
	defer pool.Close()

	held, err := OpenHeld(t.Context(), pool, OpenOpts{
		URL:    srv.URL + "/start",
		Width:  400,
		Height: 300,
	})
	testutil.FailErr(t, "open held page with redirect", err)
	defer func() { _ = held.Close(t.Context()) }()

	wantLanded := srv.URL + "/landed"
	if got := held.CurrentURL(); got != wantLanded {
		t.Fatalf("CurrentURL after redirect = %q, want %q (TargetURL=%q)", got, wantLanded, held.TargetURL)
	}

	var observed string
	_, err = held.Act(t.Context(), []CaptureAction{
		{Type: "click", ActionLocator: ActionLocator{Selector: "#go"}},
		{Type: "click", ActionLocator: ActionLocator{Selector: "["}},
	}, func(_ CaptureAction, _ json.RawMessage) { observed = held.CurrentURL() })
	if err == nil {
		t.Fatal("expected the second action to fail")
	}

	wantNext := srv.URL + "/next"
	if observed != wantNext {
		t.Fatalf("observer saw %q, want %q", observed, wantNext)
	}
	if got := held.CurrentURL(); !strings.EqualFold(got, wantNext) {
		t.Fatalf("CurrentURL after click navigation = %q, want %q", got, wantNext)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := held.Reload(ctx, 0, 0, "", nil); err == nil || held.CurrentURL() != "" {
		t.Fatalf("canceled reload left URL %q, error %v", held.CurrentURL(), err)
	}
}
