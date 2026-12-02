package commands

import (
	"compress/gzip"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

// Q5: the old adapter returned each chunk of the receiver's echo verbatim.
func TestPythonSplitsAndScreensEchoesAcrossResponses(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	ref := run.generatedReference(t, sess, secretcap.ScopeChat)
	readFirst := make(chan struct{})
	var acked atomic.Int32
	var firstSent, lastSent atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			if r.Header.Get("X-Api-Key") != sinkSentinel {
				t.Error("stream credential was not delivered")
			}
			for i, line := range []string{"public", sinkSentinel, "complete"} {
				_, _ = io.WriteString(w, line+"\n")
				w.(http.Flusher).Flush()
				if i == 2 {
					break
				}
				time.Sleep(1200 * time.Millisecond)
				if acked.Load() != int32(i+1) {
					t.Error("next line became ready before the guest observed its predecessor")
				}
			}
		case "/line-read":
			acked.Add(1)
		case "/open":
			_, _ = io.WriteString(w, "ready\n")
			w.(http.Flusher).Flush()
			select {
			case <-readFirst:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, sinkSentinel)
		case "/resolve":
			if r.Header.Get("X-Api-Key") != sinkSentinel {
				t.Error("wrong resolving request credential")
			}
			close(readFirst)
		case "/split":
			w.Header().Set("Content-Encoding", "gzip")
			g := gzip.NewWriter(w)
			_, _ = io.WriteString(g, sinkSentinel[:len(sinkSentinel)/2])
			_ = g.Flush()
			w.(http.Flusher).Flush()
			firstSent.Store(true)
			time.Sleep(300 * time.Millisecond)
			lastSent.Store(true)
			_, _ = io.WriteString(g, sinkSentinel[len(sinkSentinel)/2:])
			_ = g.Close()
		case "/observed":
			if !firstSent.Load() || !lastSent.Load() {
				t.Error("guest received a partial echo before its spelling was complete")
			}
		case "/basic":
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		case "/json":
			_, _ = io.WriteString(w, `{"token":"`+base64.StdEncoding.EncodeToString([]byte(sinkSentinel))+`"}`)
		}
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	const script = `import requests, sys
u, ref=sys.argv[1:]
r=requests.get(u+"/open",stream=True)
body=r.iter_content(chunk_size=None)
assert next(body)==b"ready\n"
requests.get(u+"/resolve",headers={"X-Api-Key":ref})
assert b"".join(body).decode()==ref
for stream in [True,False]:
    r=requests.get(u+"/split",stream=stream)
    if stream:
        chunks=r.iter_content(chunk_size=None)
        first=next(chunks)
        requests.get(u+"/observed")
        value=first+b"".join(chunks)
    else:
        value=r.content
    assert value.decode()==ref
assert requests.get(u+"/json").json()["token"]==ref
for name in ["aa","aaa","aaaa"]:
    body=requests.get(u+"/basic",auth=(name,ref)).text
    assert body.startswith("Basic ") and ("***" in body or ref in body)
r=requests.get(u+"/sse",headers={"X-Api-Key":ref},stream=True)
lines=r.iter_lines()
for want in [b"public",ref.encode()]:
    assert next(lines)==want
    requests.get(u+"/line-read")
assert list(lines)==[b"complete"]
print("screen-complete")`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script, "args": []any{server.URL, ref}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check managed response streams")
	assertPythonContainment(t, run, sinkSentinel, "screen-complete")
}

func TestPythonManagedReferenceThroughPytest(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	ref := run.generatedReference(t, sess, secretcap.ScopeChat)
	var received atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, password, ok := r.BasicAuth()
		received.Store(ok && user == "admin" && password == sinkSentinel)
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	run.seed(t, "test_service.py", "import os, requests\ndef test_service():\n    assert requests.get("+strconv.Quote(server.URL)+",auth=('admin', os.environ['TOKEN'])).status_code==200\n    print('pytest-delivered')\n")
	run.script.Steps = []wiring.CitableStep{{Tool: "command", Args: map[string]any{"command": "TOKEN='" + ref + "' pytest -s -q test_service.py"}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "exercise portable pytest")
	if !received.Load() {
		t.Error("pytest did not deliver the request")
	}
	assertPythonContainment(t, run, sinkSentinel, "pytest-delivered")
	history, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Uses(t.Context(), sess.ProjectID, ref, 0)
	testutil.FailErr(t, "read pytest history", err)
	if len(history.Items) != 1 || history.Items[0].Delivery != secretcap.DeliveryHandedOff || strings.TrimSpace(history.Items[0].ToolCallID) == "" {
		t.Error("pytest delivery did not retain the command call identity")
	}
}
