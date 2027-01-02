package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/browserengine"
	"github.com/lycaon/lycaon/internal/browserengine/browsertest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

// orderPage submits an order in every way a step can, each moving the page to /done while the
// step is still being observed. orders counts what reached the server.
func orderPage(t *testing.T) (url string, orders *atomic.Int32) {
	t.Helper()
	orders = new(atomic.Int32)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/done" {
			orders.Add(1)
			_, _ = fmt.Fprint(w, `<title>Done</title><h1>Order placed</h1><button id="again">Order again</button>
<button id="thanks" onclick="this.textContent='Thanked'">Thank</button>`)
			return
		}
		_, _ = fmt.Fprint(w, `<title>Order</title>
<button id="later" onclick="setTimeout(() => location.assign('/done'), 50)">Order later</button>
<button id="asked" onclick="fetch('/check').then(() => location.assign('/done'))">Order after a check</button>
<form action="/done"><input id="note" name="note"><button id="send">Send</button></form>
<select id="plan" onchange="location.assign('/done')"><option value="">None</option><option value="pro">Pro</option></select>
<input id="code" oninput="location.assign('/done')">`)
	}))
	t.Cleanup(server.Close)
	return server.URL, orders
}

type movedResult struct {
	OK     bool `json:"ok"`
	Effect struct {
		DocumentReplaced bool   `json:"document_replaced"`
		URL              string `json:"url"`
	} `json:"effect"`
	Idle  json.RawMessage `json:"idle"`
	State struct {
		Title string `json:"title"`
	} `json:"state"`
}

func TestAStepThatMovesThePageIsDoneOnce(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	on := func(selector string) ActionLocator { return ActionLocator{Selector: selector} }
	for name, step := range map[string]CaptureAction{
		"click then a timer":    {Type: "click", ActionLocator: on("#later")},
		"click then a request":  {Type: "click", ActionLocator: on("#asked")},
		"click submits a form":  {Type: "click", ActionLocator: on("#send")},
		"typing submits a form": {Type: "type", ActionLocator: on("#note"), Value: "two\n"},
		"filling a field":       {Type: "fill", ActionLocator: on("#code"), Value: "1234"},
		"selecting an option":   {Type: "select", ActionLocator: on("#plan"), Value: "pro"},
	} {
		t.Run(name, func(t *testing.T) {
			url, orders := orderPage(t)
			held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: url, Width: 500, Height: 400})
			testutil.FailErr(t, "open page", err)
			t.Cleanup(func() { _ = held.Close(t.Context()) })
			report, err := held.Act(t.Context(), []CaptureAction{step, {Type: "wait_for", ActionLocator: ActionLocator{Text: "Order placed"}}}, nil)
			testutil.FailErr(t, "drive the order", err)
			var got movedResult
			testutil.FailErr(t, "decode the step's result", json.Unmarshal(report.Results[0], &got))
			if !got.OK || !got.Effect.DocumentReplaced || !strings.HasPrefix(got.Effect.URL, url+"/done") || got.State.Title != "Done" {
				t.Fatalf("step result = %s, want it done and the page on the next document", report.Results[0])
			}
			if got.Idle != nil {
				t.Fatalf("step result = %s, want the next document idle", report.Results[0])
			}
			if n := orders.Load(); n != 1 {
				t.Fatalf("%d orders reached the server, want 1", n)
			}
		})
	}
}

func TestEveryDriveModeFollowsThePageToItsNextDocument(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	for _, mode := range []string{"record", CaptureModeScreenshot, CaptureModeFilmstrip, CaptureModeTimeline} {
		for _, failing := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failing=%v", mode, failing), func(t *testing.T) {
				url, orders := orderPage(t)
				// The second step's target exists only on the document the first one leads to.
				second := CaptureAction{Type: "click", ActionLocator: ActionLocator{Selector: "#thanks"}}
				if failing {
					second = CaptureAction{Type: "select", ActionLocator: ActionLocator{Selector: "#again"}, Value: "x"}
				}
				actions := []CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#later"}}, second}
				var results []json.RawMessage
				var err error
				if mode == "record" {
					held, openErr := OpenHeld(t.Context(), pool, OpenOpts{URL: url, Width: 500, Height: 400})
					testutil.FailErr(t, "open page", openErr)
					t.Cleanup(func() { _ = held.Close(t.Context()) })
					var rec Recording
					rec, err = held.Record(t.Context(), actions, RecordOpts{}, nil)
					results = rec.Results
				} else {
					var out CaptureResult
					out, err = (&CapturePool{Pool: pool}).Capture(t.Context(), CaptureRequest{URL: url, Width: 500, Height: 400, Mode: mode, Actions: actions})
					results = out.ActionLog
				}
				if n := orders.Load(); n != 1 {
					t.Fatalf("%d orders reached the server, want 1", n)
				}
				if !failing {
					testutil.FailErr(t, "drive across documents", err)
					if len(results) != 2 || !strings.Contains(string(results[1]), "Thanked") {
						t.Fatalf("results = %s", results)
					}
					return
				}
				var rej *browserengine.RejectError
				if !errors.As(err, &rej) || rej.Code != policycode.CaptureActionFailed || rej.Data["index"] != 1 {
					t.Fatalf("failure = %v, want the second step's", err)
				}
				done := rej.Data["completed_actions"].([]completedAction)
				if len(done) != 1 || !done[0].DocumentReplaced {
					t.Fatalf("completed = %+v, want the first step, after which the page moved", done)
				}
				if rej.Data["input_sent"] != nil {
					t.Fatalf("a step that found no select control reported input: %+v", rej.Data)
				}
			})
		}
	}
}

// A wait keeps its question when the page moves while it is asked.
func TestAWaitSurvivesAReload(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	var ready atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if ready.Load() {
			_, _ = fmt.Fprint(w, `<h1>Built</h1>`)
			return
		}
		ready.Store(true)
		_, _ = fmt.Fprint(w, `<h1>Building</h1><script>onload = () => setTimeout(() => location.reload(), 1500)</script>`)
	}))
	t.Cleanup(server.Close)
	held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: server.URL, Width: 400, Height: 300})
	testutil.FailErr(t, "open page", err)
	t.Cleanup(func() { _ = held.Close(t.Context()) })
	_, err = held.Act(t.Context(), []CaptureAction{{Type: "wait_for", ActionLocator: ActionLocator{Text: "Built"}}}, nil)
	testutil.FailErr(t, "wait across a reload", err)
}

// A page that never becomes idle uses up the drive's time; the click before that is done.
func TestAStepOnAPageThatNeverBecomesIdleIsStillReported(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/stream" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<button id="go" onclick="this.textContent='Went'; fetch('/stream')">Go</button>`)
	}))
	t.Cleanup(server.Close)
	held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: server.URL, Width: 400, Height: 300})
	testutil.FailErr(t, "open page", err)
	t.Cleanup(func() { _ = held.Close(t.Context()) })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	report, err := held.Act(ctx, []CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#go"}}}, nil)
	testutil.FailErr(t, "click on a page that keeps loading", err)
	var got struct {
		OK   bool `json:"ok"`
		Idle struct {
			Reached *bool `json:"reached"`
		} `json:"idle"`
	}
	testutil.FailErr(t, "decode result", json.Unmarshal(report.Results[0], &got))
	if !got.OK || got.Idle.Reached == nil || *got.Idle.Reached {
		t.Fatalf("result = %s, want the click done and the page not idle", report.Results[0])
	}
}

// slowOrder is a page whose order form is answered only once answer is closed.
func slowOrder(t *testing.T, pool *Pool, answer <-chan struct{}) (*HeldPage, string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/orders" {
			select {
			case <-answer:
			case <-r.Context().Done():
			}
			_, _ = fmt.Fprint(w, `<title>Done</title><h1>Order placed</h1>`)
			return
		}
		_, _ = fmt.Fprint(w, `<title>Order</title><form action="/orders" method="post"><button id="send">Send</button></form>`)
	}))
	t.Cleanup(server.Close)
	held, err := OpenHeld(t.Context(), pool, OpenOpts{URL: server.URL, Width: 400, Height: 300})
	testutil.FailErr(t, "open page", err)
	t.Cleanup(func() { _ = held.Close(t.Context()) })
	return held, server.URL
}

var sendOrder = []CaptureAction{{Type: "click", ActionLocator: ActionLocator{Selector: "#send"}}}

// The server answers well after the page before it has become quiet.
func TestAStepWaitsForASlowNextDocument(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	answer := make(chan struct{})
	held, _ := slowOrder(t, pool, answer)
	timer := time.AfterFunc(2*time.Second, func() { close(answer) })
	defer timer.Stop()
	report, err := held.Act(t.Context(), sendOrder, nil)
	testutil.FailErr(t, "send the order", err)
	var got movedResult
	testutil.FailErr(t, "decode the step's result", json.Unmarshal(report.Results[0], &got))
	if !got.OK || !got.Effect.DocumentReplaced || got.State.Title != "Done" || report.Evidence.PendingNavigation != nil {
		t.Fatalf("result = %s, pending %+v, want the next document", report.Results[0], report.Evidence.PendingNavigation)
	}
}

// A document that outlasts the time of a call is named by it, and by the calls after it that
// cannot read the page.
func TestACallNamesTheDocumentThePageIsStillLoading(t *testing.T) {
	if testing.Short() {
		t.Skip("browser navigation")
	}
	browsertest.SkipIfNoBrowser(t)
	pool := newCaptureTestPool("")
	t.Cleanup(pool.Close)
	answer := make(chan struct{})
	held, url := slowOrder(t, pool, answer)
	within := func(d time.Duration) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), d)
		t.Cleanup(cancel)
		return ctx
	}
	report, err := held.Act(within(8*time.Second), sendOrder, nil)
	testutil.FailErr(t, "send the order", err)
	if got := report.Evidence.PendingNavigation; got == nil || *got != (PendingNavigation{Method: "POST", URL: url + "/orders"}) {
		t.Fatalf("pending navigation = %+v, want the order", got)
	}
	_, snapshotErr := held.Snapshot(within(2*time.Second), SnapshotOpts{})
	_, actErr := held.Act(within(2*time.Second), sendOrder, nil)
	_, measureErr := MeasureHeld(within(2*time.Second), held, "page", MeasureRequest{Selectors: []string{"#send"}})
	for name, err := range map[string]error{"snapshot": snapshotErr, "act": actErr, "measure": measureErr} {
		rej := &browserengine.RejectError{}
		if !errors.As(err, &rej) || rej.Data["navigation_pending"] != true {
			t.Fatalf("%s: %v, want it to say the next document was still loading", name, err)
		}
	}
	close(answer)
	report, err = held.Act(t.Context(), []CaptureAction{{Type: "wait_for", ActionLocator: ActionLocator{Text: "Order placed"}}}, nil)
	testutil.FailErr(t, "wait for the order", err)
	if report.Evidence.PendingNavigation != nil {
		t.Fatalf("pending navigation = %+v after it arrived", report.Evidence.PendingNavigation)
	}
}
