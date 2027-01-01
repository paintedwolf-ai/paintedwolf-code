package browser

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every way to another document leaves behind what the document before it did.
func TestASnapshotCoversOnlyTheDocumentThePageShows(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	click := func(id string) func(*testing.T, *HeldPage) {
		return func(t *testing.T, held *HeldPage) {
			report, err := held.Act(t.Context(), []CaptureAction{
				{Type: "click", ActionLocator: ActionLocator{Selector: id}, Wait: "idle"},
				{Type: "wait_for", ActionLocator: ActionLocator{Text: "Repaired"}},
			}, nil)
			testutil.FailErr(t, "load another document", err)
			got := report.Evidence
			if len(got.Errors) != 1 || !got.Errors[0].EarlierDocument || !strings.Contains(got.Errors[0].Message, "leaving") {
				t.Fatalf("drive errors = %+v, want the one of the document it left, marked", got.Errors)
			}
			if got.LogEarlierLines != 1 || len(got.Log) != 2 || !strings.Contains(got.Log[0], "left") || !strings.Contains(got.Log[1], "repaired ready") {
				t.Fatalf("drive log = %q, %d from the earlier document", got.Log, got.LogEarlierLines)
			}
			if document := got.Network[0]; document.Type != "document" || document.EarlierDocument || document.AtMS != 0 {
				t.Fatalf("the new document's request = %+v, want it to start that document", document)
			}
		}
	}
	for name, move := range map[string]func(*testing.T, *HeldPage){
		"page opened again": func(t *testing.T, held *HeldPage) {
			testutil.FailErr(t, "open the page again", held.Reload(t.Context(), 0, 0, "", nil))
		},
		"page reloads itself": click("#again"),
		"link to a page":      click("#next"),
	} {
		t.Run(name, func(t *testing.T) {
			var repaired atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".js") {
					w.Header().Set("Content-Type", "text/javascript")
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				if repaired.Load() {
					_, _ = fmt.Fprint(w, `<title>Repaired</title><h1>Repaired</h1><script src="/new.js"></script><script>console.log("repaired ready")</script>`)
					return
				}
				_, _ = fmt.Fprint(w, `<title>Broken</title>
<script>function leave() { console.log("left"); setTimeout(() => { throw new Error("leaving"); }, 0); }</script>
<button id="again" onclick="leave(); setTimeout(() => location.reload(), 50)">Again</button>
<button id="next" onclick="leave(); setTimeout(() => location.assign('/next'), 50)">Next</button>
<script src="/old.js"></script>
<script>console.log("broken ready"); throw new Error("broken")</script>`)
			}))
			t.Cleanup(server.Close)
			held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: server.URL, Width: 400, Height: 300})
			testutil.FailErr(t, "open page", err)
			t.Cleanup(func() { _ = held.Close(t.Context()) })
			before, err := held.Snapshot(t.Context(), SnapshotOpts{})
			testutil.FailErr(t, "snapshot of the broken page", err)
			if len(before.Errors) != 1 || len(before.Log) != 1 {
				t.Fatalf("broken page: errors %+v, log %q", before.Errors, before.Log)
			}
			repaired.Store(true)
			move(t, held)
			after, err := held.Snapshot(t.Context(), SnapshotOpts{})
			testutil.FailErr(t, "snapshot of the repaired page", err)
			if len(after.Errors) != 0 || after.LogEarlierLines != 0 || len(after.Log) != 1 || !strings.Contains(after.Log[0], "repaired ready") {
				t.Fatalf("repaired page: errors %+v, log %q", after.Errors, after.Log)
			}
			if _, old := requestTo(after.Network, "/old.js"); old {
				t.Fatalf("the repaired page lists the earlier document's requests: %+v", after.Network)
			}
			if _, own := requestTo(after.Network, "/new.js"); !own || after.Network[0].Type != "document" || after.Network[0].AtMS != 0 {
				t.Fatalf("network = %+v, want the shown document's requests from its own start", after.Network)
			}
		})
	}
}

func TestAOneShotCaptureKeepsWhatEveryDocumentOfItsDriveDid(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/next" {
			_, _ = fmt.Fprint(w, `<title>Next</title><script>throw new Error("second")</script>`)
			return
		}
		_, _ = fmt.Fprint(w, `<title>First</title><a href="/next">Next page</a><script>throw new Error("first")</script>`)
	}))
	t.Cleanup(server.Close)
	for _, mode := range []string{CaptureModeScreenshot, CaptureModeFilmstrip} {
		out, err := (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{
			URL: server.URL, Width: 400, Height: 300, Mode: mode,
			Actions: []CaptureAction{{Type: "click", ActionLocator: ActionLocator{Role: "link", Text: "Next page"}, Wait: "idle"}},
		})
		testutil.FailErr(t, "capture", err)
		if len(out.Errors) != 2 || !out.Errors[0].EarlierDocument || out.Errors[1].EarlierDocument {
			t.Fatalf("%s: errors = %+v, want both, the first one marked as the earlier document's", mode, out.Errors)
		}
	}
}
