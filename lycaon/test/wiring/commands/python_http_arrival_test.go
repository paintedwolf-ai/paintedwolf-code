package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonAndCurlFlushedResponse(t *testing.T) {
	for _, mode := range []string{"iter_content(4)", "iter_content(chunk_size=None)", "iter_lines()", "raw.read(16)"} {
		t.Run(mode, func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			if run.h.Commands.PortablePython() == nil {
				t.Skip("staged portable Python is unavailable")
			}
			blocks := []string{"lineone\n", "linetwo\n", "linetre\n"}
			read := "for part in r." + mode + ":\n seen.append(part)\n requests.get(url+'/ack')"
			switch mode {
			case "iter_content(4)":
				blocks = blocks[:2]
				read = "for i,part in enumerate(r.iter_content(4)):\n assert len(part)==4\n seen.append(part)\n if i%2==1: requests.get(url+'/ack')"
			case "raw.read(16)":
				read = "seen=[r.raw.read(16),r.raw.read(16)]\nassert list(map(len,seen))==[16,8]"
			}
			var ackCount atomic.Int32
			ack := make(chan struct{}, 3)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ack" {
					ackCount.Add(1)
					ack <- struct{}{}
					return
				}
				for _, b := range blocks {
					io.WriteString(w, b)
					w.(http.Flusher).Flush()
					if r.URL.Path == "/guest" && mode != "raw.read(16)" {
						select {
						case <-ack:
						case <-r.Context().Done():
							return
						case <-time.After(5 * time.Second):
							t.Error("next write waited for an unobserved chunk")
							return
						}
					}
				}
			}))
			defer server.Close()
			port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
			if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "response", "fixture", nil) {
				t.Fatal("grant failed")
			}
			expected := strings.Join(blocks, "")
			guestExpected := expected
			if mode == "iter_lines()" {
				guestExpected = strings.ReplaceAll(expected, "\n", "")
			}
			code := fmt.Sprintf("import requests\nurl=%q\nr=requests.get(url+'/guest',stream=True)\nseen=[]\n%s\nassert b''.join(seen)==%q.encode()", server.URL, read, guestExpected)
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s " + server.URL + "/curl"}}
			s := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			promptAnsweringCards(t, s, "observe a flushed response")
			res := lastPythonResponse(t, run)
			curl := s.outcome(t, "call-c")
			if !res.CleanCompletion || res.ExitCode != 0 || curl.Status != 0 || strings.TrimSpace(curl.Stdout) != strings.TrimSpace(expected) {
				t.Fatalf("response mismatch: python exit=%d curl exit=%d bytes=%d", res.ExitCode, curl.Status, len(curl.Stdout))
			}
			if mode != "raw.read(16)" && int(ackCount.Load()) != len(blocks) {
				t.Fatal("a write was not acknowledged during the response")
			}
		})
	}
}
