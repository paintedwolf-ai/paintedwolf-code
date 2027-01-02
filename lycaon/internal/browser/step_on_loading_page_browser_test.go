package browser

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

const buttonsForLoadingPage = `<button id="ask">Ask</button><button id="again" onclick="this.textContent='Asked again'">Again</button><p id="out"></p>`

// loadingPage serves a page whose #ask button runs onAsk. /stream writes markup until the
// client leaves, and /silent never answers.
func loadingPage(t *testing.T, onAsk string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/silent":
			<-r.Context().Done()
		case "/stream":
			_, _ = fmt.Fprint(w, buttonsForLoadingPage)
			tick := time.NewTicker(50 * time.Millisecond)
			defer tick.Stop()
			for {
				_, _ = fmt.Fprint(w, `<i>word</i> `)
				_ = http.NewResponseController(w).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-tick.C:
				}
			}
		default:
			_, _ = fmt.Fprintf(w, `%s<script>document.querySelector('#ask').onclick = () => { %s }</script>`, buttonsForLoadingPage, onAsk)
		}
	}))
	t.Cleanup(server.Close)
	return server.URL
}

const (
	askByFetch = `fetch('/stream').then(async (answer) => {
  const reader = answer.body.getReader();
  for (;;) { await reader.read(); document.querySelector('#out').append('word '); }
})`
	askByXHR = `const request = new XMLHttpRequest(); request.open('GET', '/stream');
request.onprogress = () => document.querySelector('#out').append('word '); request.send()`
	askAndHearNothing = `document.querySelector('#out').textContent = 'word'; fetch('/silent')`
	startClock        = `setInterval(() => { document.querySelector('#out').textContent = 'word ' + performance.now() }, 50)`
	openStream        = `location.assign('/stream')`
)

func TestStepsGoOnWhileThePageKeepsLoading(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	for _, tc := range []struct{ name, onAsk, open string }{
		{"a streamed answer", askByFetch, "/stream"},
		{"a streamed answer to an XMLHttpRequest", askByXHR, "/stream"},
		{"a request without an answer", askAndHearNothing, "/silent"},
		{"a page that never stops changing", startClock, ""},
		{"a next document that never ends", openStream, "/stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := loadingPage(t, tc.onAsk)
			held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: url, Width: 500, Height: 400})
			testutil.FailErr(t, "open page", err)
			t.Cleanup(func() { _ = held.Close(t.Context()) })
			report, err := held.Act(t.Context(), []CaptureAction{
				{Type: "click", ActionLocator: ActionLocator{Selector: "#ask"}},
				{Type: "click", ActionLocator: ActionLocator{Selector: "#again"}},
				{Type: "wait_for", ActionLocator: ActionLocator{Text: "word"}},
			}, nil)
			testutil.FailErr(t, "drive the page while it loads", err)
			if len(report.Results) != 3 || !strings.Contains(string(report.Results[1]), "Asked again") {
				t.Fatalf("results = %s, want every step done", report.Results)
			}
			var got struct {
				Idle struct {
					Reached *bool `json:"reached"`
				} `json:"idle"`
				Open []OpenRequest `json:"open_requests"`
			}
			testutil.FailErr(t, "decode the click's result", json.Unmarshal(report.Results[0], &got))
			if got.Idle.Reached == nil || *got.Idle.Reached {
				t.Fatalf("result = %s, want the page not idle", report.Results[0])
			}
			if tc.open == "" {
				if len(got.Open) != 0 {
					t.Fatalf("open requests = %+v, want none", got.Open)
				}
			} else if len(got.Open) != 1 || got.Open[0] != (OpenRequest{Method: "GET", URL: url + tc.open}) {
				t.Fatalf("open requests = %+v, want %s", got.Open, tc.open)
			}
			// The page is still loading when the next drive begins.
			_, err = held.Act(t.Context(), []CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#again"}}}, nil)
			testutil.FailErr(t, "click on the page that is still loading", err)
		})
	}
}

// A wait for something that never comes ends by its own deadline, inside the call's time.
func TestAWaitOnALoadingPageReportsItsOwnDeadline(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: loadingPage(t, askByFetch), Width: 500, Height: 400})
	testutil.FailErr(t, "open page", err)
	t.Cleanup(func() { _ = held.Close(t.Context()) })
	_, err = held.Act(t.Context(), []CaptureAction{
		{Type: "click", ActionLocator: ActionLocator{Selector: "#ask"}},
		{Type: "wait_for", ActionLocator: ActionLocator{Selector: "#absent"}},
	}, nil)
	rej := &browserengine.RejectError{}
	if !errors.As(err, &rej) || rej.Code != policycode.CaptureActionFailed || rej.Data["index"] != 1 || rej.Data["step_deadline_expired"] != true {
		t.Fatalf("failure = %v, want the wait's own deadline", err)
	}
	if done := rej.Data["completed_actions"].([]completedAction); len(done) != 1 {
		t.Fatalf("completed = %+v, want the click", done)
	}
}
