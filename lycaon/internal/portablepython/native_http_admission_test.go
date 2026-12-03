package portablepython_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
)

func TestNativeGuestObserverRefusalEndsRun(t *testing.T) {
	svc := newRealPortablePythonService(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	defer server.Close()
	code := fmt.Sprintf("import requests\ntry:\n requests.get(%q)\nexcept BaseException:\n print('caught')\nfinally:\n print('continued')", server.URL)
	res, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		Mode: pythonruntime.ModeCode, Code: code, CallID: "admission", SessionID: "admission", Actor: "implement", View: "workspace",
		HTTP: pyhttpfixture.Authority(t, server),
		Policy: func(_ context.Context, op pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			kind := pythonruntime.DecisionAllow
			if op.Family == pythonruntime.EffectHTTP {
				kind = pythonruntime.DecisionStop
			}
			return pythonadmission.PolicyDecision{Kind: kind, Reason: "review reached HTTP"}
		},
	})
	testutil.FailErr(t, "run guest", err)
	if hits.Load() != 0 || res.CleanCompletion || res.Stop == nil || res.Stop.Code != pythonruntime.StopEffectNotAllowed || strings.Contains(res.Stdout, "caught") || strings.Contains(res.Stdout, "continued") {
		t.Fatalf("receiver hits=%d stopped=%v continued=%t", hits.Load(), res.Stop, res.Stdout != "")
	}
}
