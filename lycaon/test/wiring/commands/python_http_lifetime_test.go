package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonResponseLifetimes(t *testing.T) {
	for _, row := range []struct {
		name     string
		read     string
		interval time.Duration
		writes   int
	}{
		{"stream progresses", "assert list(requests.get(url,timeout=2,stream=True).iter_lines())==[b'ok']*10", 500 * time.Millisecond, 10},
		{"buffer progresses", "assert requests.get(url,timeout=2).text=='ok\\n'*10", 500 * time.Millisecond, 10},
		{"default stream beyond 30 seconds", "assert list(requests.get(url,stream=True).iter_lines())==[b'ok']*18", 2 * time.Second, 18},
		{"close", "r.close()", 0, 1},
		{"abandon", "", 0, 1},
		{"idle timeout", "try:\n r.raw.read(8)\nexcept requests.RequestException as err:\n assert url.partition('?')[0] in str(err) and 'query_marker' not in str(err)\nelse:\n raise AssertionError('stalled read returned')", 0, 1},
	} {
		t.Run(row.name, func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			if run.h.Commands.PortablePython() == nil {
				t.Skip("staged portable Python is unavailable")
			}
			closed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(closed)
				for range row.writes {
					if _, err := io.WriteString(w, "ok\n"); err != nil {
						return
					}
					w.(http.Flusher).Flush()
					if row.interval == 0 {
						<-r.Context().Done()
						return
					}
					select {
					case <-r.Context().Done():
						return
					case <-time.After(row.interval):
					}
				}
			}))
			defer server.CloseClientConnections()
			t.Cleanup(server.Close)
			port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
			if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "lifetime", "fixture", nil) {
				t.Fatal("loopback grant failed")
			}
			code := fmt.Sprintf("import requests\nurl=%q\n", server.URL+"/lifetime?query_marker=omitted")
			if row.interval == 0 {
				code += "r=requests.get(url,stream=True,timeout=2)\nassert r.raw.read(3)==b'ok\\n'\n"
			}
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code + row.read + "\nprint('complete')"}}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			testutil.FailErr(t, "run script", session.prompt(t.Context()))
			res := lastPythonResponse(t, run)
			if !res.CleanCompletion || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "complete" {
				t.Fatalf("Python exit=%d stop=%v", res.ExitCode, res.Stop)
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("receiver still had an open response after the guest ended")
			}
		})
	}
}
