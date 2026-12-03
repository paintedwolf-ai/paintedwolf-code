package commands

import (
	"compress/gzip"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonResponseLifetimes(t *testing.T) {
	for _, row := range []struct {
		name, script      string
		timeout, interval time.Duration
		writes            int
	}{
		{"stream progresses", "assert list(requests.get(url,timeout=2,stream=True).iter_lines())==[b'ok']*10", 2 * time.Second, 500 * time.Millisecond, 10},
		{"buffer progresses", "assert requests.get(url,timeout=2).text=='ok\\n'*10", 2 * time.Second, 500 * time.Millisecond, 10},
		{"default stream beyond 30 seconds", "assert list(requests.get(url,stream=True).iter_lines())==[b'ok']*18", outboundhttp.DefaultTimeout, 2 * time.Second, 18},
		{"close", "r=requests.get(url,stream=True); assert r.raw.read(3)==b'ok\\n'; assert requests.get(url.partition('?')[0]+'/status').status_code==409; r.close(); assert requests.get(url.partition('?')[0]+'/ack',timeout=1).status_code==204", 0, 0, 1},
		{"abandon", "r=requests.get(url,stream=True); assert r.raw.read(3)==b'ok\\n'", 0, 0, 1},
		{"idle timeout", "", 2 * time.Second, 0, 0},
		{"coded idle timeout", "", 2 * time.Second, 0, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			svc := requirePythonHTTPRuntime(t, run)
			clock := pyhttpfixture.NewReadClock()
			if row.timeout > 0 {
				svc.SetHTTPReadTimer(clock.Start)
			}
			closed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/status") {
					select {
					case <-closed:
						w.WriteHeader(http.StatusNoContent)
					default:
						w.WriteHeader(http.StatusConflict)
					}
					return
				}
				if strings.HasSuffix(r.URL.Path, "/ack") {
					select {
					case <-closed:
						w.WriteHeader(http.StatusNoContent)
					case <-r.Context().Done():
					}
					return
				}
				defer close(closed)
				if row.name == "coded idle timeout" {
					w.Header().Set("Content-Encoding", "gzip")
				}
				w.(http.Flusher).Flush()
				if row.writes == 0 {
					if got := clock.Advance(r.Context(), row.timeout/2); got != row.timeout {
						t.Errorf("first read timeout = %s, want %s", got, row.timeout)
						return
					}
					if row.name == "coded idle timeout" {
						writer := gzip.NewWriter(w)
						if _, err := io.WriteString(writer, "ok\n"); err != nil {
							t.Error("write encoded fixture")
							return
						}
						if err := writer.Flush(); err != nil {
							t.Error("flush encoded fixture")
							return
						}
					} else if _, err := io.WriteString(w, "ok\n"); err != nil {
						return
					}
					w.(http.Flusher).Flush()
					if got := clock.Advance(r.Context(), row.timeout); got != row.timeout {
						t.Errorf("configured read timeout = %s, want %s", got, row.timeout)
					}
					<-r.Context().Done()
					return
				}
				for range row.writes {
					if row.timeout > 0 {
						if got := clock.Advance(r.Context(), row.interval); got != row.timeout {
							t.Errorf("configured read timeout = %s, want %s", got, row.timeout)
							return
						}
					}
					if _, err := io.WriteString(w, "ok\n"); err != nil {
						return
					}
					w.(http.Flusher).Flush()
				}
				if row.timeout == 0 {
					<-r.Context().Done()
				}
			}))
			defer server.Close()
			defer server.CloseClientConnections()
			port := server.Listener.Addr().(*net.TCPAddr).AddrPort().Port()
			if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "lifetime", "fixture", nil) {
				t.Fatal("loopback grant failed")
			}
			script := row.script
			if row.writes == 0 {
				script = `r=requests.get(url,stream=True,timeout=2)
assert r.raw.read(3)==b'ok\n'
try:
 r.raw.read(8)
except requests.Timeout as err:
 assert 'timed out' in str(err) and url.partition('?')[0] in str(err) and 'query_marker' not in str(err)
else:
 raise AssertionError('stalled read returned')`
			}
			code := fmt.Sprintf("import requests\nurl=%q\n%s\nprint('complete')", server.URL+"/lifetime?query_marker=omitted", script)
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			testutil.FailErr(t, "run script", session.prompt(t.Context()))
			res := lastPythonResponse(t, run)
			if !res.CleanCompletion || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "complete" {
				t.Fatalf("Python exit=%d stop=%v", res.ExitCode, res.Stop)
			}
			testutil.AwaitClosed(t, "receiver observes response closed", closed)
		})
	}
}
