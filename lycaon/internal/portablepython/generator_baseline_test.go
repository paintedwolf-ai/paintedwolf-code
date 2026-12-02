package portablepython_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestGeneratorUploadBaseline(t *testing.T) {
	svc := newRealPortablePythonService(t)
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	src := "import requests, sys\ntry:\n requests.post(sys.argv[1], data=(b for b in [b'one',b'two']))\nexcept TypeError as e:\n print(type(e).__name__,str(e))"
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{CallID: "generator", SessionID: "generator", Actor: "implement", View: "workspace", Mode: pythonruntime.ModeCode, Code: src, Args: []string{server.URL}})
	testutil.FailErr(t, "invoke staged Python", err)
	if !resp.CleanCompletion || !strings.Contains(resp.Stdout, "TypeError") || hits.Load() != 0 {
		t.Fatalf("completion=%v receiver=%d stdout=%q stderr=%q", resp.CleanCompletion, hits.Load(), resp.Stdout, resp.Stderr)
	}
	t.Logf("receiver=%d guest=%s", hits.Load(), strings.TrimSpace(resp.Stdout))
}
