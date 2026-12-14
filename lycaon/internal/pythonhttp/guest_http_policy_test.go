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
		code      pythonruntime.StopCode
	}{
		{"invalid JSON", "{", allow, nil, pythonruntime.StopEffectNotAllowed},
		{"invalid prepared body", `{"url":"http://127.0.0.1","body_base64":"!"}`, allow, nil, pythonruntime.StopEffectNotAllowed},
		{"invalid URL", `{"url":"http://%zz"}`, allow, nil, pythonruntime.StopEffectNotAllowed},
		{"observer error", `{"url":"http://127.0.0.1"}`, admissionResult{err: errors.New("unpublished error")}, nil, pythonruntime.StopEffectNotAllowed},
		{"observer stop", `{"url":"http://127.0.0.1"}`, admissionResult{decision: pythonruntime.OperationDecision{Kind: pythonruntime.DecisionStop, Stop: &pythonruntime.TerminalStop{Code: pythonruntime.StopWorkLimitExceeded}}}, nil, pythonruntime.StopWorkLimitExceeded},
		{"untyped policy error", `{"url":"http://127.0.0.1"}`, allow, errors.New("unpublished decision failure"), pythonruntime.StopEffectNotAllowed},
		{"cancelled approval", `{"url":"http://127.0.0.1"}`, allow, context.Canceled, pythonruntime.StopCancelled},
		{"typed policy error", `{"url":"http://127.0.0.1"}`, allow, toolrejection.RefuseControlledHeader("Upgrade"), "HTTP_REQUEST_HEADER_CONTROLLED"},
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
	authority.Tool.Invocation.EntryTool = "command"
	authority.Deps.Boundary = sandbox.NewBoundary(sandbox.Config{}, []sandbox.ToolProfile{{ID: toolprofiles.DefaultToolProfileID, Tools: map[string]bool{"command": true}}})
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
	if a.ToolName != "command" || b.ToolName != a.ToolName || a.ActionID != "execution" || b.ActionID != a.ActionID || first == second || a.ToolCallID != b.ToolCallID || a.ToolCallID != authority.Tool.Identity.ToolCallID || a.CommandLine != "Python HTTP GET" {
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
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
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
	if stop := latch.Stop(); stop == nil || stop.Code != toolrejection.OutboundSecretScreenFailedCode || asks.Load() != 1 || hits.Load() != 0 {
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
