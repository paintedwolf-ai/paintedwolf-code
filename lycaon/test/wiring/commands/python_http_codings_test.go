package commands

import (
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonAndCurlResponseCodings(t *testing.T) {
	for _, coding := range []string{"gzip", "deflate", "br", "head", "repeated"} {
		t.Run(coding, func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			if run.h.Commands.PortablePython() == nil {
				t.Skip("staged portable Python is unavailable")
			}
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				if coding == "head" {
					if r.Method != http.MethodHead {
						t.Error("expected HEAD")
					}
					w.Header().Set("Content-Length", "99999999999")
					return
				}
				if coding == "repeated" {
					w.Header().Add("Set-Cookie", "z=first")
					w.Header().Add("Set-Cookie", "a=second")
					w.Header().Add("Content-Encoding", "gzip")
					w.Header().Add("Content-Encoding", "deflate")
					outer := zlib.NewWriter(w)
					inner := gzip.NewWriter(outer)
					io.WriteString(inner, "decoded")
					inner.Close()
					outer.Close()
					return
				}
				w.Header().Set("Content-Encoding", coding)
				if coding == "br" {
					io.WriteString(w, "undecodable")
					return
				}
				var writer io.WriteCloser
				if coding == "gzip" {
					writer = gzip.NewWriter(w)
				} else {
					writer = zlib.NewWriter(w)
				}
				io.WriteString(writer, "decoded")
				writer.Close()
			}))
			defer server.Close()
			port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
			if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "coding", "fixture", nil) {
				t.Fatal("grant failed")
			}
			code := fmt.Sprintf("import requests\nurl=%q\n", server.URL)
			flags := "--compressed"
			wantHits := int32(3)
			switch coding {
			case "head":
				code += "r=requests.head(url); assert r.status_code==200 and r.content==b''"
				flags = "-I"
				wantHits = 2
			case "repeated":
				code += "r=requests.get(url); assert r.headers['Set-Cookie']=='z=first, a=second' and r.headers['Content-Encoding']=='gzip, deflate' and r.text=='decoded'"
				wantHits = 2
			case "br":
				code += "try:\n requests.get(url)\nexcept requests.exceptions.ContentDecodingError:\n pass\nelse:\n raise AssertionError('unsupported response returned')"
				wantHits = 2
			default:
				code += fmt.Sprintf("r=requests.get(url); assert r.headers['Content-Encoding']==%q and r.text=='decoded'\nassert requests.get(url,stream=True).raw.read()==b'decoded'", coding)
			}
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s " + flags + " " + server.URL}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			promptAnsweringCards(t, session, "read response via Python and command")
			res := lastPythonResponse(t, run)
			curl := session.outcome(t, "call-c")
			if !res.CleanCompletion || res.ExitCode != 0 || hits.Load() != wantHits {
				t.Fatalf("python exit=%d stop=%v total hits=%d", res.ExitCode, res.Stop, hits.Load())
			}
			if coding == "br" {
				if curl.Status != 61 || curl.Stdout != "" {
					t.Fatalf("unsupported coding curl exit=%d bytes=%d", curl.Status, len(curl.Stdout))
				}
			} else if curl.Status != 0 || (coding != "head" && strings.TrimSpace(curl.Stdout) != "decoded") {
				t.Fatalf("curl exit=%d body bytes=%d", curl.Status, len(curl.Stdout))
			}
		})
	}
}
