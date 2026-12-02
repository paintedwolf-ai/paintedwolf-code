package commands

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonAndCurlResponseSize(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var largeRequests, buffered, uploads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stream":
			largeRequests.Add(1)
			block := bytes.Repeat([]byte{'a'}, 64<<10)
			for range 1120 {
				if _, err := w.Write(block); err != nil {
					return
				}
			}
		case "/buffered":
			buffered.Add(1)
			w.Header().Set("Content-Length", "67108865")
			w.WriteHeader(http.StatusOK)
		case "/upload":
			uploads.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "limits", "fixture", nil) {
		t.Fatal("loopback grant failed")
	}
	code := fmt.Sprintf("import requests\nurl=%q\n", server.URL) + `r=requests.get(url+'/stream',stream=True)
assert sum(map(len,r.iter_content(65536)))==70*1024*1024
for path in ['/buffered','/stream']:
 try:
  requests.get(url+path)
 except requests.RequestException as err:
  assert '67108864' in str(err)
 else:
  raise AssertionError('oversize response returned')
try:
 requests.post(url+'/upload',data=(part for part in [b'one',b'two']))
except requests.RequestException as err:
 assert str(err)=='Streamed upload bodies are not supported. Pass the body as bytes.'
else:
 raise AssertionError('iterator upload proceeded')`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s " + server.URL + "/buffered"}, {Command: "curl -s " + server.URL + "/stream"}}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	promptAnsweringCards(t, session, "check request and response size limits")
	res := lastPythonResponse(t, run)
	curl := session.outcome(t, "call-c")
	largeCurl := session.outcome(t, "call-d")
	if !res.CleanCompletion || res.ExitCode != 0 || curl.Status != 63 || curl.Stdout != "" || buffered.Load() != 2 || largeCurl.Status != 63 || largeCurl.Stdout != "" || largeRequests.Load() != 3 || uploads.Load() != 0 {
		t.Fatalf("python exit=%d curl exit=%d output bytes=%d large reads=%d buffered reads=%d uploads=%d", res.ExitCode, curl.Status, len(curl.Stdout), largeRequests.Load(), buffered.Load(), uploads.Load())
	}
}

// Flush the head without a length so the host must count the bytes actually read.
func TestPythonStreamThroughputLimitPlusOne(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	block := bytes.Repeat([]byte{'x'}, 64<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		for range (1 << 30) / len(block) {
			if _, err := w.Write(block); err != nil {
				return
			}
		}
		_, _ = w.Write([]byte{'x'})
	}))
	defer server.Close()
	port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "stream limit", "fixture", nil) {
		t.Fatal("loopback grant failed")
	}
	code := fmt.Sprintf(`import requests
r=requests.get(%q,stream=True)
received=0
try:
 for chunk in r.iter_content(65536):
  received+=len(chunk)
except requests.RequestException as err:
 assert received==1073741824 and '1073741824' in str(err)
else:
 raise AssertionError('throughput limit exceeded')`, server.URL)
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	promptAnsweringCards(t, session, "read a streamed response at its throughput boundary")
	res := lastPythonResponse(t, run)
	if !res.CleanCompletion || res.ExitCode != 0 {
		t.Fatalf("python exit=%d clean=%t", res.ExitCode, res.CleanCompletion)
	}
}
