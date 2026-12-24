package curl

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type allowRequests struct{}

func (allowRequests) Admit(context.Context, pythonruntime.ReachedOperation) (pythonruntime.OperationDecision, error) {
	return pythonruntime.OperationDecision{Kind: pythonruntime.DecisionAllow}, nil
}

func (allowRequests) RecordOutcome(context.Context, string, pythonruntime.OperationOutcome) {}

// curl and Python report the same effect for the same failed request.
func TestCurlAndPythonAgreeOnFailedRequests(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect-to-drop":
			http.Redirect(w, r, "/drop", http.StatusTemporaryRedirect)
			return
		case "/answer-then-drop":
			w.Header().Set("Content-Length", "10")
			_, _ = io.WriteString(w, "part")
			_ = http.NewResponseController(w).Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	})
	server := fixedServer(t, handler)
	untrusted := httptest.NewTLSServer(handler)
	defer untrusted.Close()
	closed := httptest.NewServer(nil)
	authority := pyhttpfixture.Authority(t, server, closed)
	authority.Tool.Local.LoopbackConnectPorts = append(authority.Tool.Local.LoopbackConnectPorts, untrusted.Listener.Addr().(*net.TCPAddr).AddrPort().Port())
	closed.Close()
	h := newHarness(t)
	for _, tc := range []struct {
		name, url string
		status    int
		want      toolcontract.EffectCertainty
	}{
		{"connection refused", closed.URL + "/", 7, toolcontract.EffectNone},
		{"untrusted certificate", untrusted.URL + "/", 60, toolcontract.EffectNone},
		{"no answer", server.URL + "/drop", 52, toolcontract.EffectUnknown},
		{"no answer after a redirect", server.URL + "/redirect-to-drop", 56, toolcontract.EffectUnknown},
		{"answer cut short", server.URL + "/answer-then-drop", 18, toolcontract.EffectCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evidence := pythonadmission.NewMemoryEvidenceStore()
			adapter := pythonhttp.NewGuestHTTPAdapter(authority, "execution", "call", allowRequests{}, evidence, pythonruntime.NewStopLatch(nil))
			request, err := json.Marshal(map[string]any{"method": http.MethodDelete, "url": tc.url, "redirects": "safe"})
			testutil.FailErr(t, "encode request", err)
			_, _ = adapter.HandleJSON(t.Context(), request)
			adapter.CloseAll()
			records := evidence.HTTPRecords()
			if len(records) != 1 {
				t.Fatalf("python records %+v", records)
			}
			r := h.curl(t.Context(), "-s", "-L", "-X", http.MethodDelete, tc.url)
			if r.result.Status != tc.status {
				t.Fatalf("curl settled %+v %v, want status %d", r.result, r.err, tc.status)
			}
			if r.result.EffectCertainty != tc.want || records[0].EffectCertainty != tc.want {
				t.Fatalf("curl %q, python %q, want %q", r.result.EffectCertainty, records[0].EffectCertainty, tc.want)
			}
		})
	}
}
