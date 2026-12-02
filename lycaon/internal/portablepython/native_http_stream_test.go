package portablepython_test

import (
	"compress/gzip"
	"compress/zlib"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonhttp/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

func runStreamingScript(t *testing.T, svc *portablepython.Service, server *httptest.Server, code string, bufferLimit, streamLimit int64) *portablepython.ToolResponse {
	t.Helper()
	authority := pyhttpfixture.Authority(t, server)
	if bufferLimit != 0 {
		authority.BufferedLimit = bufferLimit
	}
	if streamLimit != 0 {
		authority.StreamLimit = streamLimit
	}
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		Mode: pythonruntime.ModeCode, Code: "import requests,sys\nurl=sys.argv[1]\n" + code, Args: []string{server.URL},
		CallID: "stream-fixture", SessionID: "stream-session", View: "workspace", Actor: "implement", HTTP: authority,
		Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "execute streaming guest", err)
	if !resp.CleanCompletion || resp.ExitCode != 0 {
		t.Fatalf("guest exit=%d stop=%v stderr=%s", resp.ExitCode, resp.Stop, resp.Stderr)
	}
	return resp
}

// S1–S3: acknowledge each chunk with a separate request while the sender
// still has the connection open. A buffered iter_lines cannot unblock it.
func TestNativeGuestStreamingArrival(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for _, code := range []string{"r.iter_lines()", "r.iter_content(chunk_size=None)", "r.raw.stream(64)", "iter(lambda:r.raw.read1(64),b'')"} {
		t.Run(code, func(t *testing.T) {
			ack := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/ack" {
					ack <- struct{}{}
					return
				}
				for i := 0; i < 3; i++ {
					fmt.Fprintf(w, "line%d\n", i)
					w.(http.Flusher).Flush()
					select {
					case <-ack:
					case <-r.Context().Done():
						return
					case <-time.After(4 * time.Second):
						t.Error("guest did not observe line before next send")
						return
					}
				}
			}))
			defer server.Close()
			runStreamingScript(t, svc, server, "r=requests.get(url,stream=True)\nseen=[]\nfor part in "+code+":\n seen.append(part.rstrip())\n requests.get(url+'/ack')\nassert seen == [b'line0',b'line1',b'line2']", 0, 0)
		})
	}
}

func TestNativeGuestDecodedBodies(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for _, coding := range []string{"gzip", "deflate", "br"} {
		t.Run(coding, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Accept-Encoding") != "gzip, deflate" {
					t.Error("host did not advertise supported codings")
				}
				w.Header().Set("Content-Encoding", coding)
				var enc io.WriteCloser
				switch coding {
				case "gzip":
					enc = gzip.NewWriter(w)
				case "deflate":
					enc = zlib.NewWriter(w)
				default:
					io.WriteString(w, "unsupported")
					return
				}
				io.WriteString(enc, "decoded text")
				enc.Close()
			}))
			defer server.Close()
			code := fmt.Sprintf("r=requests.get(url)\nassert r.text=='decoded text' and r.headers['Content-Encoding']==%q\nassert requests.get(url,stream=True).raw.read()==b'decoded text'", coding)
			if coding == "br" {
				code = "try:\n requests.get(url)\nexcept requests.exceptions.ContentDecodingError:\n pass\nelse:\n raise AssertionError('unsupported coding delivered')"
			}
			runStreamingScript(t, svc, server, code, 0, 0)
		})
	}
}

func TestNativeGuestBodyLimits(t *testing.T) {
	svc := newRealPortablePythonService(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/head":
			w.Header().Set("Content-Length", "99999999999")
		case "/known":
			w.Header().Set("Content-Length", "67108865")
			w.WriteHeader(200)
		case "/large":
			block := strings.Repeat("a", 64<<10)
			for range 1120 {
				if _, err := io.WriteString(w, block); err != nil {
					return
				}
			}
		default:
			w.(http.Flusher).Flush()
			io.WriteString(w, strings.Repeat("x", 4097))
		}
	}))
	defer server.Close()
	t.Run("stream over lowered bound", func(t *testing.T) {
		runStreamingScript(t, svc, server, `r=requests.get(url,stream=True)
n=0
try:
 for part in r.iter_content(257):
  n+=len(part)
except requests.RequestException as error:
 assert '4096' in str(error) and n==4096
else:
 raise AssertionError("body exceeded the bound")`, 0, 4096)
	})
	t.Run("buffered and head", func(t *testing.T) {
		runStreamingScript(t, svc, server, `assert requests.head(url+'/head').content==b''
try:
 requests.get(url+'/known')
except requests.RequestException as error:
 assert '67108864' in str(error)
else:
 raise AssertionError("oversized response returned")`, 0, 0)
	})
	t.Run("stream beyond buffered limit", func(t *testing.T) {
		runStreamingScript(t, svc, server, "assert sum(len(b) for b in requests.get(url+'/large',stream=True).iter_content(65536))==70*1024*1024", 0, 0)
	})
}

func TestNativeGuestTimeoutAndClose(t *testing.T) {
	svc := newRealPortablePythonService(t)
	for _, row := range []struct {
		name, read string
		interval   time.Duration
		lines      int
	}{
		{"buffered continues", "assert requests.get(url,timeout=2).text=='line\\n'*10", 500 * time.Millisecond, 10},
		{"stream continues", "assert list(requests.get(url,timeout=2,stream=True).iter_lines())==[b'line']*10", 500 * time.Millisecond, 10},
		{"default continues", "assert list(requests.get(url,stream=True).iter_lines())==[b'line']*18", 2 * time.Second, 18},
		{"read fills", "r=requests.get(url,stream=True); assert r.raw.read(8)==b'line\\nlin' and r.raw.read()==b'e\\n'", 400 * time.Millisecond, 2},
	} {
		t.Run(row.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for range row.lines {
					io.WriteString(w, "line\n")
					w.(http.Flusher).Flush()
					select {
					case <-time.After(row.interval):
					case <-r.Context().Done():
						return
					}
				}
			}))
			defer server.Close()
			runStreamingScript(t, svc, server, row.read, 0, 0)
		})
	}
	for _, action := range []string{"close", "abandon", "timeout"} {
		t.Run(action, func(t *testing.T) {
			closed := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(closed)
				io.WriteString(w, "a")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			code := "r=requests.get(url,timeout=1,stream=True); assert r.raw.read1(1)==b'a'\n"
			switch action {
			case "close":
				code += "r.close()"
			case "timeout":
				code += "try:\n r.raw.read1(1)\nexcept requests.RequestException:\n pass\nelse:\n raise AssertionError('idle read completed')"
			}
			resp := runStreamingScript(t, svc, server, code, 0, 0)
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("connection remained open")
			}
			records := resp.AdmissionEvidence.HTTPRecords()
			if len(records) != 1 || records[0].BodyComplete || records[0].BytesReceived != 1 {
				t.Fatal("unfinished response recorded incorrectly")
			}
		})
	}
}

func TestNativeGuestPreparedHeaders(t *testing.T) {
	svc := newRealPortablePythonService(t)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Header.Get("Connection") == "close" {
			t.Error("forwarded connection header")
		}
		if r.URL.Path == "/credentials" {
			name, password, ok := r.BasicAuth()
			if !ok || name != "admin" || password != "fixture" || r.Header.Get("Cookie") != "session=plain" {
				t.Error("credential fields did not arrive")
			}
		}
		io.WriteString(w, "ok")
	}))
	defer server.Close()
	runStreamingScript(t, svc, server, `assert requests.get(url).text=='ok'
assert requests.get(url, headers={'cOnNeCtIoN':'close'}).text=='ok'
assert requests.get(url+'/credentials',auth=('admin','fixture'),headers={'Cookie':'session=plain'}).text=='ok'`, 0, 0)
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		Mode: pythonruntime.ModeCode, Code: "import requests,sys; requests.get(sys.argv[1],headers={'Upgrade':'other'})", Args: []string{server.URL}, CallID: "host-header", Actor: "implement", SessionID: "headers", View: "workspace", HTTP: pyhttpfixture.Authority(t, server),
		Policy: func(context.Context, pythonruntime.ReachedOperation) pythonadmission.PolicyDecision {
			return pythonadmission.PolicyDecision{Kind: pythonruntime.DecisionAllow}
		},
	})
	testutil.FailErr(t, "invoke controlled header", err)
	if hits.Load() != 3 || resp.Stop == nil || resp.Stop.Code != "HTTP_REQUEST_HEADER_CONTROLLED" {
		t.Fatalf("hits=%d stop=%v", hits.Load(), resp.Stop)
	}
}

func TestNativeGuestConnectionFailureAndEmptyStatus(t *testing.T) {
	svc := newRealPortablePythonService(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/absent":
			w.WriteHeader(http.StatusNoContent)
		case "/cached":
			w.Header().Set("Content-Length", "99999999999")
			w.WriteHeader(http.StatusNotModified)
		}
	}))
	runStreamingScript(t, svc, server, `for path,status in [('/absent',204),('/cached',304)]:
 r=requests.get(url+path,stream=True)
 assert r.status_code==status and r.raw.read()==b''`, 0, 0)
	server.Close()
	runStreamingScript(t, svc, server, `try:
 requests.get(url)
except requests.RequestException:
 pass
else:
 raise AssertionError("connection failure did not raise")`, 0, 0)
}

func TestNativeGuestAdmissionCountsSameOriginReplay(t *testing.T) {
	svc := newRealPortablePythonService(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
			return
		}
		io.WriteString(w, "ok")
	}))
	defer server.Close()
	resp := runStreamingScript(t, svc, server, "assert requests.post(url+'/start',data=b'payload').text=='ok'", 0, 0)
	records := resp.AdmissionEvidence.HTTPRecords()
	if len(records) != 1 || records[0].BytesSent != 14 || records[0].BytesReceived != 2 || !records[0].BodyComplete || len(records[0].Redirects) != 1 {
		t.Fatal("exchange did not retain both transmitted bodies and the terminal response")
	}
}
