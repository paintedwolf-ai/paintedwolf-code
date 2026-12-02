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
	if run.h.Commands.PortablePython() == nil {
		t.Skip("staged portable Python is unavailable")
	}
	var pythonStreams, buffered, uploads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stream":
			pythonStreams.Add(1)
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
try:
 requests.get(url+'/buffered')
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
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s " + server.URL + "/buffered"}}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	promptAnsweringCards(t, session, "check request and response size limits")
	res := lastPythonResponse(t, run)
	curl := session.outcome(t, "call-c")
	if !res.CleanCompletion || res.ExitCode != 0 || curl.Status != 63 || curl.Stdout != "" || buffered.Load() != 2 || pythonStreams.Load() != 1 || uploads.Load() != 0 {
		t.Fatalf("python exit=%d curl exit=%d output bytes=%d large reads=%d buffered reads=%d uploads=%d", res.ExitCode, curl.Status, len(curl.Stdout), pythonStreams.Load(), buffered.Load(), uploads.Load())
	}
}
