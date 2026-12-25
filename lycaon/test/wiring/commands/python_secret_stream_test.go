package commands

import (
	"compress/gzip"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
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
	random := make([]byte, 24)
	_, err := rand.Read(random)
	testutil.FailErr(t, "generate bounded echo fixture", err)
	t.Run("generated", func(t *testing.T) { checkPythonStreamEchoes(t, base64.RawURLEncoding.EncodeToString(random)) })
	t.Run("punctuation", func(t *testing.T) { checkPythonStreamEchoes(t, "p@ss:w\"or\\d&é") })
}

func checkPythonStreamEchoes(t *testing.T, value string) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: "stream", Name: "stream fixture", Purpose: "verify response screening", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: value, Format: secretcap.FormatBase64URL, EntropyBits: 128})
	testutil.FailErr(t, "create managed stream fixture", err)
	ref := put.Metadata.Reference
	readFirst := make(chan struct{})
	lineRead := make(chan struct{}, 2)
	var firstSent, lastSent atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sse":
			if r.Header.Get("X-Api-Key") != value {
				t.Error("stream credential was not delivered")
			}
			for i, line := range []string{"public", value, "complete"} {
				_, _ = io.WriteString(w, line+"\n")
				w.(http.Flusher).Flush()
				if i == 2 {
					break
				}
				pacing := time.NewTimer(1200 * time.Millisecond)
				select {
				case <-lineRead:
				case <-r.Context().Done():
					pacing.Stop()
					return
				}
				select {
				case <-pacing.C:
				case <-r.Context().Done():
					pacing.Stop()
					return
				}
			}
		case "/line-read":
			lineRead <- struct{}{}
		case "/open":
			_, _ = io.WriteString(w, "ready\n")
			w.(http.Flusher).Flush()
			select {
			case <-readFirst:
			case <-r.Context().Done():
				return
			}
			_, _ = io.WriteString(w, value)
		case "/resolve":
			if r.Header.Get("X-Api-Key") != value {
				t.Error("wrong resolving request credential")
			}
			close(readFirst)
		case "/split":
			w.Header().Set("Content-Encoding", "gzip")
			g := gzip.NewWriter(w)
			_, _ = io.WriteString(g, value[:len(value)/2])
			_ = g.Flush()
			w.(http.Flusher).Flush()
			firstSent.Store(true)
			// Keep the specified gap while observing an early guest read.
			select {
			case <-time.After(300 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			lastSent.Store(true)
			_, _ = io.WriteString(g, value[len(value)/2:])
			_ = g.Close()
		case "/observed":
			if !firstSent.Load() || !lastSent.Load() {
				t.Error("guest received a partial echo before its spelling was complete")
			}
		case "/basic":
			_, _ = io.WriteString(w, r.Header.Get("Authorization"))
		case "/json":
			_, _ = io.WriteString(w, `{"token":"`+base64.StdEncoding.EncodeToString([]byte(value))+`"}`)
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
r=requests.get(u+"/sse",headers={"X-Api-Key":ref},stream=True,timeout=10)
lines=r.iter_lines()
for want in [b"public",ref.encode()]:
    assert next(lines)==want
    requests.get(u+"/line-read")
assert list(lines)==[b"complete"]
print("screen-complete")`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script, "args": []any{server.URL, ref}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check managed response streams")
	assertPythonContainment(t, run, value, "screen-complete")
}

func TestPythonShorterManagedEchoAtEOF(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	const short = "bounded-eof-fixture"
	const long = short + "-extended"
	var refs []string
	for i, value := range []string{short, long} {
		name := "eof" + strconv.Itoa(i)
		put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{
			ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: name,
			Name: name, Purpose: "verify both managed prefixes at EOF", Scope: secretcap.ScopeChat,
			Origin: secretcap.OriginGenerated, Value: value, Format: secretcap.FormatBase64URL, EntropyBits: 128,
		})
		testutil.FailErr(t, "create managed prefix fixture", err)
		refs = append(refs, put.Metadata.Reference)
	}
	var deliveries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Short") != short || r.Header.Get("X-Long") != long {
			t.Error("the recipient did not receive both managed header values")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		deliveries.Add(1)
		_, _ = io.WriteString(w, short)
	}))
	defer server.Close()
	grantPythonReceiver(t, run, server)
	const script = `import requests, sys
url, shorter, longer = sys.argv[1:]
assert shorter != longer
response = requests.get(url, headers={"X-Short": shorter, "X-Long": longer}, stream=True)
assert response.status_code == 200
assert b"".join(response.iter_content(chunk_size=3)) == shorter.encode()
print("both-bindings-screened")`
	runRecordSteps(t, run, wiring.CitableStep{Tool: "python", Args: map[string]any{
		"code": script, "args": []any{server.URL, refs[0], refs[1]},
	}})
	if deliveries.Load() != 1 {
		t.Error("expected one authorized delivery to the managed-prefix recipient")
	}
	assertPythonContainment(t, run, short, "both-bindings-screened")
	assertPythonContainment(t, run, long, "both-bindings-screened")
}

func TestPythonManagedReferenceThroughPytest(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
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

func TestPythonManagedPytestRefusalProjection(t *testing.T) {
	for _, kind := range []string{"outside slot", "protected redirect"} {
		t.Run(kind, func(t *testing.T) {
			run, sess := newSecretSinkRun(t)
			requirePythonHTTPRuntime(t, run)
			ref := run.generatedReference(t, sess, secretcap.ScopeChat)
			const next = "https://follow.invalid/landing"
			var calls atomic.Int32
			receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/start" || r.Header.Get("X-Fixture") != sinkSentinel {
					t.Error("approved receiver did not get the intended request")
				}
				w.Header().Set("Location", next+"?fixture="+sinkSentinel)
				w.WriteHeader(http.StatusFound)
			}))
			defer receiver.Close()
			grantPythonReceiver(t, run, receiver)
			url := receiver.URL + "/start"
			statement := "requests.get(" + strconv.Quote(url) + ",headers={'X-Fixture':ref})"
			wantCode := "HTTP_REQUEST_FAILED"
			if kind == "outside slot" {
				statement = "requests.post(" + strconv.Quote(url) + ",json={ref:'ordinary'})"
				wantCode = "SECRET_REFERENCE_OUTSIDE_SINK"
			}
			run.seed(t, "test_refusal.py", "import os, requests\ndef test_request():\n    ref=os.environ['FIXTURE']\n    "+statement+"\n")
			run.script.Steps = []wiring.CitableStep{{Command: "FIXTURE='" + ref + "' pytest -q test_refusal.py"}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}
			promptApprovingRecommended(t, session, "run the managed pytest request")
			outcome := session.outcome(t, "call-b")
			if outcome.Refusal == nil || outcome.Refusal.Code != wantCode {
				t.Fatalf("managed pytest lost its typed refusal; observed code %q", outcome.StopCode)
			}
			data, err := json.Marshal(outcome.Refusal.Details)
			testutil.FailErr(t, "read settled command refusal facts", err)
			var facts struct {
				PythonGuest bool     `json:"python_guest"`
				Position    string   `json:"secret_request_position"`
				Refs        []string `json:"redirect_secret_references"`
				Hops        []struct {
					URL      string   `json:"url"`
					Location string   `json:"location"`
					Status   int      `json:"status"`
					Refs     []string `json:"redirect_secret_references"`
				} `json:"redirects"`
			}
			testutil.FailErr(t, "decode settled command refusal facts", json.Unmarshal(data, &facts))
			if !facts.PythonGuest {
				t.Fatal("missing Python provenance")
			}
			if kind == "outside slot" {
				if calls.Load() != 0 || facts.Position != "json_key" || len(facts.Refs) != 0 || len(facts.Hops) != 0 {
					t.Fatal("outside-slot pytest refusal lost its placement or reached the receiver")
				}
				return
			}
			if calls.Load() != 1 || facts.Position != "" || !slices.Equal(facts.Refs, []string{ref}) || len(facts.Hops) != 1 {
				t.Fatal("pytest redirect refusal lost its reference or its single hop")
			}
			h := facts.Hops[0]
			if h.Status != http.StatusFound || h.URL != url || h.Location != next || !slices.Equal(h.Refs, []string{ref}) {
				t.Fatal("pytest refused hop lost its safe recipient, status or references")
			}
		})
	}
}
