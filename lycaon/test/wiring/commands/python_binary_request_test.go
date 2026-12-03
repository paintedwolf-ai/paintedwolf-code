package commands

import (
	"bytes"
	"crypto/rand"
	"crypto/sha3"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonPreparedBinaryRequestDoesNotEnterRecords(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	seed := make([]byte, 32)
	_, err := rand.Read(seed)
	testutil.FailErr(t, "generate per-run binary fixture seed", err)
	short := []byte{0, 255, 254}
	large := sha3.SumSHAKE256(seed, 1<<20)
	var correct atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := short
		if r.URL.Path == "/large" {
			want = large
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, want) {
			t.Error("prepared bytes differ from the reference body")
			return
		}
		correct.Add(1)
	}))
	defer server.Close()
	port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "python-request", "fixture", nil) {
		t.Fatal("granting the binary fixture receiver failed")
	}
	const code = `import hashlib, requests, sys
url,seed=sys.argv[1:]
assert requests.post(url+"/short",data=bytes((0,255,254))).status_code==200
assert requests.post(url+"/large",data=hashlib.shake_256(bytes.fromhex(seed)).digest(1<<20)).status_code==200
print("binary-transferred")`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{server.URL, hex.EncodeToString(seed)}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "verify binary request bytes")
	result := lastPythonResponse(t, run)
	if correct.Load() != 2 || !result.CleanCompletion || !strings.Contains(result.Stdout, "binary-transferred") {
		t.Fatal("both byte-for-byte comparisons must complete")
	}
	check := func(data []byte) {
		for _, b := range [][]byte{short, large[:96], []byte(base64.StdEncoding.EncodeToString(short)), []byte(base64.StdEncoding.EncodeToString(large[:96])), []byte(hex.EncodeToString(large[:96])), []byte(`\u0000\ufffd\ufffd`), []byte(`"body_base64"`), []byte(`"body_text"`)} {
			if bytes.Contains(data, b) {
				t.Fatal("a retained surface re-encoded the prepared body")
			}
		}
	}
	var input []byte
	err = run.h.DB.QueryRowContext(t.Context(), `SELECT json_extract(call.value, '$.args') FROM messages, json_each(messages.tool_calls_json) call
WHERE messages.session_id = ? AND json_extract(call.value, '$.name') = 'python'`, run.session).Scan(&input)
	testutil.FailErr(t, "read stored Python call arguments", err)
	if !bytes.Contains(input, []byte("binary-transferred")) {
		t.Fatal("missing stored Python source")
	}
	check(input)
	msgs, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read transcript", err)
	for _, m := range msgs {
		raw, err := json.Marshal(m)
		testutil.FailErr(t, "encode stored message input", err)
		check(raw)
		check([]byte(m.Content))
	}
	dir := filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts")
	files, err := os.ReadDir(dir)
	testutil.FailErr(t, "read retained operation inputs", err)
	executions, admissions := false, false
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(dir, f.Name()))
		testutil.FailErr(t, "read retained record", err)
		check(data)
		switch f.Name() {
		case "executions.jsonl":
			executions = bytes.Contains(data, []byte("binary-transferred"))
		case "admissions.jsonl":
			admissions = bytes.Contains(data, []byte("/large")) && bytes.Contains(data, []byte("/short"))
		}
	}
	if !executions || !admissions {
		t.Fatal("the stored source and both admitted inputs must be observed")
	}
}

func TestPythonOrdinaryPreparedFormsAndJSONKeepWireBytes(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	form := bytes.Repeat([]byte("device=desk%2f01&name=A+B&&"), 8192)
	doc := []byte("[" + strings.Repeat("1.00, ", 32768) + `"\u0061"]`)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := form
		if r.URL.Path == "/json" {
			want = doc
		}
		actual, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(actual, want) {
			t.Error("ordinary prepared bytes changed at the receiver")
			return
		}
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port)
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "prepared-body", "fixture", nil) {
		t.Fatal("granting the prepared-body receiver failed")
	}
	const code = `import requests,sys
u=sys.argv[1]
form='device=desk%2f01&name=A+B&&'*8192
doc='['+'1.00, '*32768+r'"\u0061"]'
assert requests.post(u+'/form',data=form,headers={'Content-Type':'application/x-www-form-urlencoded'}).status_code==204
assert requests.post(u+'/json',data=doc,headers={'Content-Type':'application/json'}).status_code==204
print('ordinary-bodies-complete')`
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{srv.URL}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "verify ordinary prepared request bytes")
	out := lastPythonResponse(t, run)
	if hits.Load() != 2 || !out.CleanCompletion || !strings.Contains(out.Stdout, "ordinary-bodies-complete") {
		t.Fatal("both exact ordinary prepared bodies must reach the receiver")
	}
}

func TestPythonPreparesMalformedPercentInRequestURL(t *testing.T) {
	run, sess := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var hits atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/ordinary%zz" || r.URL.Query().Get("part") != "%zz" {
			t.Error("prepared URL changed the literal percent text")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer receiver.Close()
	grantPythonReceiver(t, run, receiver)
	const code = "import requests,sys\nr=requests.get(sys.argv[1]+'/ordinary%zz?part=%zz')\nassert r.status_code==204\nprint('percent-complete')"
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{receiver.URL}}}}
	promptApprovingRecommended(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}, "check literal percent text in a request")
	out := lastPythonResponse(t, run)
	if hits.Load() != 1 || !out.CleanCompletion || strings.TrimSpace(out.Stdout) != "percent-complete" {
		t.Fatal("ordinary percent input did not complete once")
	}
}
