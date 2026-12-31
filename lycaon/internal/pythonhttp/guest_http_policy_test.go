package pythonhttp_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type admissionResult struct {
	decision pythonruntime.OperationDecision
	err      error
}

func (a admissionResult) Admit(context.Context, pythonruntime.ReachedOperation) (pythonruntime.OperationDecision, error) {
	return a.decision, a.err
}
func (admissionResult) RecordOutcome(context.Context, string, pythonruntime.OperationOutcome) {}

func TestGuestHTTPHostErrorsLatchBeforeReply(t *testing.T) {
	allow := admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}}
	for _, tc := range []struct {
		name, raw string
		observer  admissionResult
		review    error
		code      policycode.Code
	}{
		{"invalid JSON", "{", allow, nil, policycode.CommandEffectNotAllowed},
		{"invalid prepared body", `{"url":"http://127.0.0.1","body_base64":"!"}`, allow, nil, policycode.CommandEffectNotAllowed},
		{"invalid URL", `{"url":"http://%zz"}`, allow, nil, policycode.CommandEffectNotAllowed},
		{"observer error", `{"url":"http://127.0.0.1"}`, admissionResult{err: errors.New("unpublished error")}, nil, policycode.CommandEffectNotAllowed},
		{"observer stop", `{"url":"http://127.0.0.1"}`, admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionStop, Stop: &pythonruntime.TerminalStop{Code: policycode.PythonWorkLimitExceeded}}}, nil, policycode.PythonWorkLimitExceeded},
		{"untyped policy error", `{"url":"http://127.0.0.1"}`, allow, errors.New("unpublished decision failure"), policycode.CommandEffectNotAllowed},
		{"cancelled approval", `{"url":"http://127.0.0.1"}`, allow, context.Canceled, policycode.PythonCancelled},
		{"typed policy error", `{"url":"http://127.0.0.1"}`, allow, toolrejection.RefuseControlledHeader("Upgrade"), policycode.HttpRequestHeaderControlled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := pyhttpfixture.Authority(t)
			authority.ReviewLoopback = func(_ context.Context, tool tools.ToolContext, _ map[string]any, _ uint16) (tools.ToolContext, error) {
				return tool, tc.review
			}
			latch := pythonruntime.NewStopLatch(nil)
			adapter := pythonhttp.NewGuestHTTPAdapter(authority, "execution", "call", tc.observer, pythonadmission.NewMemoryEvidenceStore(), latch)
			defer adapter.CloseAll()
			_, _ = adapter.HandleJSON(t.Context(), []byte(tc.raw))
			destination := "http://127.0.0.1"
			if tc.name == "invalid JSON" || tc.name == "invalid URL" {
				destination = "HTTP destination unknown"
			}
			if got := latch.Stop(); got == nil || got.Code != tc.code || !strings.HasPrefix(got.Reason, destination+": ") {
				t.Fatalf("terminal stop = %+v, want %s", got, tc.code)
			}
		})
	}
}

func TestGuestHTTPChildEgressLifetimeAndProfile(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "public") }))
	defer server.Close()
	authority := pyhttpfixture.Authority(t, server)
	authority.Deps.Boundary = sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"python": true}}})
	commands := make(chan confine.EgressCommand, 2)
	authority.ReviewLoopback = func(ctx context.Context, tc tools.ToolContext, _ map[string]any, _ uint16) (tools.ToolContext, error) {
		if tc.Invocation.Contract.SecretReferenceSurface != toolcontract.SecretSurfaceHTTPRequest {
			t.Error("missing native HTTP secret contract")
		}
		commands <- egressgate.From(ctx).Command
		return tc, nil
	}
	latch := pythonruntime.NewStopLatch(nil)
	adapter := pythonhttp.NewGuestHTTPAdapter(authority, "execution", "call", admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}}, pythonadmission.NewMemoryEvidenceStore(), latch)
	defer adapter.CloseAll()
	open := func() string {
		t.Helper()
		raw, _ := json.Marshal(pythonhttp.GuestHTTPRequest{URL: server.URL + "/public?omit=1", Method: "GET", Stream: true})
		b, err := adapter.HandleJSON(t.Context(), raw)
		var response pythonhttp.GuestHTTPResponse
		if err != nil || json.Unmarshal(b, &response) != nil || response.StatusCode != 200 || response.StreamHandleID == "" {
			t.Fatal("open child exchange failed")
		}
		return response.StreamHandleID
	}
	first, second := open(), open()
	a, b := <-commands, <-commands
	if a.ActionID != "execution" || b.ActionID != a.ActionID || first == second || a.ToolCallID != b.ToolCallID || a.ToolCallID != authority.Tool.Identity.ToolCallID || a.CommandLine != "Python HTTP GET" {
		t.Fatal("stream handles must differ while sharing the invoking action")
	}
	adapter.CloseStream(second)
	chunk, err := adapter.ReadStreamChunk(t.Context(), first, 32)
	var read pythonhttp.GuestHTTPStreamChunk
	if err != nil || json.Unmarshal(chunk, &read) != nil || read.DataBase64 == "" || latch.Stopped() {
		t.Fatal("finishing the second exchange affected the first")
	}
}

func TestGuestHTTPScreenerErrorStopsBeforeDispatch(t *testing.T) {
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer receiver.Close()
	authority := pyhttpfixture.Authority(t, receiver)
	matcher, err := secretmatch.BuildMatcher()
	testutil.FailErr(t, "build secret matcher", err)
	fp, err := secretmatch.NewFingerprinter([]byte(strings.Repeat("x", 32)))
	testutil.FailErr(t, "configure secret matcher", err)
	matcher.SetFingerprinter(fp)
	authority.Deps.SecretMatcher = matcher
	var asks atomic.Int32
	authority.Deps.SecretAsk = func(context.Context, secretmatch.Alert) (secretmatch.Resolution, error) {
		asks.Add(1)
		return secretmatch.Resolution{}, errors.New("screen unavailable")
	}
	latch := pythonruntime.NewStopLatch(nil)
	adapter := pythonhttp.NewGuestHTTPAdapter(authority, "execution", "call", admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}}, pythonadmission.NewMemoryEvidenceStore(), latch)
	defer adapter.CloseAll()
	raw, err := json.Marshal(pythonhttp.GuestHTTPRequest{Method: "GET", URL: receiver.URL, Headers: map[string]string{"X-Subscription-Token": (rand.Text() + rand.Text())[:32]}})
	testutil.FailErr(t, "encode prepared request", err)
	_, _ = adapter.HandleJSON(t.Context(), raw)
	if stop := latch.Stop(); stop == nil || stop.Code.String() != policycode.OutboundSecretScreenFailed.String() || asks.Load() != 1 || hits.Load() != 0 {
		t.Fatalf("screen stop=%v asks=%d dispatches=%d", stop, asks.Load(), hits.Load())
	}
}

type methodObserver struct {
	admissionResult
	method any
}

func (o *methodObserver) Admit(ctx context.Context, op pythonruntime.ReachedOperation) (pythonruntime.OperationDecision, error) {
	o.method = op.Args["method"]
	return o.admissionResult.Admit(ctx, op)
}

func TestGuestHTTPMethodInAdmissionAndRecord(t *testing.T) {
	for _, tc := range []struct{ method, want string }{{"get", "GET"}, {"unsupported-method", "unknown"}} {
		t.Run(tc.want, func(t *testing.T) {
			var hits atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(receiver.Close)
			observer := &methodObserver{admissionResult: admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}}}
			evidence := pythonadmission.NewMemoryEvidenceStore()
			adapter := pythonhttp.NewGuestHTTPAdapter(pyhttpfixture.Authority(t, receiver), "execution", "call", observer, evidence, pythonruntime.NewStopLatch(nil))
			t.Cleanup(adapter.CloseAll)
			raw, err := json.Marshal(pythonhttp.GuestHTTPRequest{Method: tc.method, URL: receiver.URL})
			testutil.FailErr(t, "encode method control", err)
			_, _ = adapter.HandleJSON(t.Context(), raw)
			// A successful open returns its headers before the exchange records the body outcome.
			adapter.CloseAll()
			records := evidence.HTTPRecords()
			if observer.method != tc.want || len(records) != 1 || records[0].Method != tc.want {
				t.Fatal("admission and HTTP evidence must use the supported method or its fixed placeholder")
			}
			if (hits.Load() == 1) != (tc.want == "GET") {
				t.Fatal("only the supported method should reach the receiver")
			}
		})
	}
}

// A failed request reports what it may have done at the server, also when it
// carried no body.
func TestGuestHTTPReportsWhatAFailedRequestDid(t *testing.T) {
	var hits atomic.Int32
	drop := func(w http.ResponseWriter) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/drop":
			drop(w)
		case "/answer-then-drop":
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "part")
			_ = http.NewResponseController(w).Flush()
			drop(w)
		case "/redirect-to-drop":
			http.Redirect(w, r, "/drop", http.StatusTemporaryRedirect)
		}
	}))
	defer server.Close()
	closed := httptest.NewServer(nil)
	authority := pyhttpfixture.Authority(t, server, closed)
	closed.Close()
	for _, tc := range []struct {
		name, method, url string
		hits              int32
		want              toolcontract.EffectCertainty
	}{
		{"answered", http.MethodDelete, server.URL + "/", 1, toolcontract.EffectCompleted},
		{"no answer", http.MethodDelete, server.URL + "/drop", 1, toolcontract.EffectUnknown},
		{"no answer to an empty body", http.MethodPost, server.URL + "/drop", 1, toolcontract.EffectUnknown},
		{"no answer after a redirect", http.MethodDelete, server.URL + "/redirect-to-drop", 2, toolcontract.EffectUnknown},
		{"answer cut short", http.MethodDelete, server.URL + "/answer-then-drop", 1, toolcontract.EffectCompleted},
		{"connection refused", http.MethodDelete, closed.URL, 0, toolcontract.EffectNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			evidence := pythonadmission.NewMemoryEvidenceStore()
			allow := admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}}
			adapter := pythonhttp.NewGuestHTTPAdapter(authority, "execution", "call", allow, evidence, pythonruntime.NewStopLatch(nil))
			request, err := json.Marshal(map[string]any{"method": tc.method, "url": tc.url, "redirects": "safe"})
			testutil.FailErr(t, "encode request", err)
			_, _ = adapter.HandleJSON(t.Context(), request)
			adapter.CloseAll()
			records := evidence.HTTPRecords()
			if len(records) != 1 || hits.Load() != tc.hits {
				t.Fatalf("records %+v, server requests %d, want %d", records, hits.Load(), tc.hits)
			}
			if records[0].EffectCertainty != tc.want {
				t.Fatalf("certainty %q, want %q: %+v", records[0].EffectCertainty, tc.want, records[0])
			}
		})
	}
}

// The operation that runs the guest learns of every response the guest gets.
func TestGuestResponsesAreReportedToTheOperation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "body") }))
	defer server.Close()
	var reported atomic.Int32
	ctx := evidence.WithExchangeProvenanceObserver(t.Context(), func(exchange evidence.ExchangeProvenance) {
		if exchange.AnyOutput {
			reported.Add(1)
		}
	})
	adapter := pythonhttp.NewGuestHTTPAdapter(pyhttpfixture.Authority(t, server), "execution", "call", admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}}, pythonadmission.NewMemoryEvidenceStore(), pythonruntime.NewStopLatch(nil))
	defer adapter.CloseAll()
	for want := int32(1); want <= 2; want++ {
		raw, err := json.Marshal(pythonhttp.GuestHTTPRequest{URL: server.URL, Method: "GET", Stream: want == 2})
		testutil.FailErr(t, "encode request", err)
		_, err = adapter.HandleJSON(ctx, raw)
		testutil.FailErr(t, "send request", err)
		if got := reported.Load(); got != want {
			t.Fatalf("%d responses reported after %d requests", got, want)
		}
	}
}
