package portablepython_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonhttp"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
)

func TestNativeGuestObserverRefusalEndsRun(t *testing.T) {
	svc := newRealPortablePythonService(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer server.Close()
	destination := server.URL + "/catalog"
	code := fmt.Sprintf("import requests\ntry:\n requests.get(%q)\nexcept BaseException:\n print('caught')\nfinally:\n print('continued')", destination+"?page=4")
	res, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		Mode: pythonruntime.ModeCode, Code: code, Caller: portablepython.Caller{
			CallID:    "admission",
			SessionID: "admission",
			Actor:     "implement",
			View:      "workspace",
		},
		HTTP: pyhttpfixture.Authority(t, server),
		Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			if op.Family == pythonruntime.EffectHTTP {
				return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionStop, Condition: pythonadmission.ConditionEffectDenied, Reason: "review reached HTTP"}
			}
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow, Reason: "review reached HTTP"}
		},
	})
	testutil.FailErr(t, "run guest", err)
	if hits.Load() != 0 || res.CleanCompletion || res.Stop == nil || res.Stop.Code != policycode.CommandEffectNotAllowed || res.Stop.Reason != destination+": review reached HTTP" || strings.Contains(res.Stdout, "caught") || strings.Contains(res.Stdout, "continued") {
		t.Fatalf("receiver hits=%d stopped=%v continued=%t", hits.Load(), res.Stop, res.Stdout != "")
	}
}

func TestGuestHTTPBridgeOwnerFailuresStopWithoutPayload(t *testing.T) {
	for _, state := range []string{"missing owner", "unknown stream", "oversize frame"} {
		t.Run(state, func(t *testing.T) {
			latch := pythonruntime.NewStopLatch(nil)
			var adapter *pythonhttp.GuestHTTPAdapter
			if state == "unknown stream" {
				adapter = pythonhttp.NewGuestHTTPAdapter(pythonhttp.HTTPAuthority{}, "execution", "call", nil, nil, latch)
			}
			bridge := portablepython.NewGuestHTTPBridgeFS(t.Context(), adapter, latch)
			f, errno := bridge.OpenFile(portablepython.GuestHTTPBridgeFile, 0, 0600)
			if errno != 0 {
				t.Fatalf("open errno %d", errno)
			}
			defer f.Close()
			if state == "oversize frame" {
				// Write bounded chunks until the host rejects this frame.
				chunk := make([]byte, 1<<20)
				for i := 0; i <= 64 && errno == 0; i++ {
					_, errno = f.Write(chunk)
				}
			} else {
				_, errno = f.Write([]byte(`{"action":"read_chunk","stream_handle_id":"missing"}`))
				if errno != 0 {
					t.Fatalf("write errno %d", errno)
				}
				buf := make([]byte, 256)
				var n int
				n, errno = f.Read(buf)
				if n != 0 {
					t.Fatal("host error returned as guest data")
				}
			}
			if errno != experimentalsys.EACCES || latch.Stop() == nil || latch.Stop().Code != policycode.CommandEffectNotAllowed || !strings.HasPrefix(latch.Stop().Reason, "HTTP destination unknown: ") {
				t.Fatal("bridge did not stop on host failure")
			}
		})
	}
}
