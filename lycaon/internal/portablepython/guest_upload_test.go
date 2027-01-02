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

// A generator previously raised TypeError while the adapter tried to convert it
// to bytes. Files were read in full. Neither may enter the host bridge.
func TestPreparedStreamedUploadsRefused(t *testing.T) {
	svc := newRealPortablePythonService(t)
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer server.Close()
	const src = `import os, requests, sys
with open(os.path.join(os.environ['TMPDIR'], 'upload'), 'wb+') as f:
    f.write(b'unchanged')
    f.seek(0)
    for body in ((b for b in [b'one',b'two']),f):
        try:
            requests.post(sys.argv[1],data=body)
        except requests.RequestException as error:
            assert str(error) == "Streamed upload bodies are not supported. Pass the body as bytes."
        else:
            raise AssertionError("streamed upload was accepted")
    assert f.tell() == 0
print('both refused')`
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{Caller: portablepython.Caller{CallID: "upload", SessionID: "upload", Actor: "implement", View: "workspace"}, Mode: pythonruntime.ModeCode, Code: src, Args: []string{server.URL}})
	testutil.FailErr(t, "invoke staged Python", err)
	if !resp.CleanCompletion || strings.TrimSpace(resp.Stdout) != "both refused" || hits.Load() != 0 {
		t.Fatalf("completion=%v receiver=%d stderr=%s", resp.CleanCompletion, hits.Load(), resp.Stderr)
	}
}
