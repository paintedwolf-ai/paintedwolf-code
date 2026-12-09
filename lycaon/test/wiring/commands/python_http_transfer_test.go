package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/limits"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonHTTPRedirectLimitParity(t *testing.T) {
	for _, hops := range []int{6, 11} {
		t.Run(strconv.Itoa(hops), func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			requirePythonHTTPRuntime(t, run)
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
				if err != nil {
					t.Errorf("bad numbered redirect path: %s", r.URL.Path)
					return
				}
				if n > 0 {
					http.Redirect(w, r, fmt.Sprintf("/%d", n-1), http.StatusFound)
					return
				}
				io.WriteString(w, "arrived")
			}))
			defer server.Close()
			grantTransferPorts(t, run, server.Listener)
			url := fmt.Sprintf("%s/%d", server.URL, hops)
			script := fmt.Sprintf("import requests\nr=requests.get(%q)\nassert r.text=='arrived' and len(r.history)==6", url)
			wantStatus, wantCount := 0, 7
			if hops == 11 {
				script = fmt.Sprintf("import requests\ntry:\n requests.get(%q)\nexcept requests.RequestException:\n pass\nelse:\n raise AssertionError('followed eleven redirects')", url)
				wantStatus, wantCount = 47, 11
			}
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script}}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			promptAnsweringCards(t, session, "follow redirects from Python")
			res := lastPythonResponse(t, run)
			if !res.CleanCompletion || res.ExitCode != 0 || int(hits.Load()) != wantCount {
				t.Fatalf("Python exit=%d stop=%v requests=%d, want %d", res.ExitCode, res.Stop, hits.Load(), wantCount)
			}
			run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "curl -s -L " + url})
			promptAnsweringCards(t, session, "follow redirects from curl")
			curl := session.outcome(t, "call-c")
			if curl.Status != wantStatus || curl.StopCode != "" || int(hits.Load()) != 2*wantCount {
				t.Fatalf("curl exit=%d stop=%s requests=%d, want exit=%d requests=%d", curl.Status, curl.StopCode, int(hits.Load())-wantCount, wantStatus, wantCount)
			}
		})
	}
}

func grantTransferPorts(t *testing.T, run *secretSinkRun, listeners ...net.Listener) {
	t.Helper()
	var ports []uint16
	for _, l := range listeners {
		ports = append(ports, l.Addr().(*net.TCPAddr).AddrPort().Port())
	}
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, ports, "HTTP transfer", "fixture", nil) {
		t.Fatal("loopback grant failed")
	}
}

func TestPythonHTTPBinaryAndBodylessTransfers(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/binary":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Method != "POST" || string(body) != "\xff\x00\x80" || r.Header.Get("Connection") != "" || r.Close {
				t.Errorf("wrong binary request: method=%s bytes=%d close=%v", r.Method, len(body), r.Close)
			}
			w.Write([]byte{0x80, 0, 0xff})
		case "/204", "/304":
			w.Header().Set("Content-Encoding", "gzip")
			status, _ := strconv.Atoi(r.URL.Path[1:])
			w.WriteHeader(status)
		default:
			t.Error("unexpected request")
		}
	}))
	defer server.Close()
	stopped, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "reserve connection-refusal fixture", err)
	grantTransferPorts(t, run, server.Listener, stopped)
	stoppedURL := "http://" + stopped.Addr().String() + "/closed"
	testutil.FailErr(t, "close connection-refusal fixture", stopped.Close())
	script := fmt.Sprintf(`import requests
url=%q
reply=requests.post(url+'/binary',data=b'\xff\x00\x80',headers={'Connection':'close'})
assert reply.content==b'\x80\x00\xff'
for status in (204,304):
 r=requests.get(url+'/'+str(status))
 assert r.status_code==status and r.content==b''
try:
 requests.get(%q+'?private_query')
except requests.RequestException as e:
 assert %q in str(e) and 'private_query' not in str(e)
else:
 raise AssertionError('closed listener answered')`, server.URL, stoppedURL, stoppedURL)
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": script}}}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	promptAnsweringCards(t, session, "check binary and bodyless transfers")
	res := lastPythonResponse(t, run)
	if !res.CleanCompletion || res.ExitCode != 0 || hits.Load() != 3 {
		t.Fatalf("Python exit=%d stop=%v hits=%d", res.ExitCode, res.Stop, hits.Load())
	}
}

func TestPythonHTTPRequestBodyRefusalParity(t *testing.T) {
	for _, method := range []string{"GET", "HEAD", "POST"} {
		t.Run(method, func(t *testing.T) {
			run, _ := newSecretSinkRun(t)
			requirePythonHTTPRuntime(t, run)
			var hits atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
			defer server.Close()
			grantTransferPorts(t, run, server.Listener)
			destination := server.URL + "/catalog"
			requested := destination + "?page=4"
			code := fmt.Sprintf("import requests\nrequests.request(%q,%q,json={'field':'value'})", method, requested)
			curl := "curl -s -X " + method + " --data a " + server.URL
			reason := method + " requests cannot carry a body; set an explicit body-capable method"
			if method == "POST" {
				run.seed(t, "upload.dat", strings.Repeat("x", limits.HTTPRequestBodyBytes+1))
				curl = "curl -s --data-binary @upload.dat " + server.URL
				code = fmt.Sprintf("import requests\nrequests.post(%q,data=b'x'*%d)", requested, limits.HTTPRequestBodyBytes+1)
				reason = fmt.Sprintf("request body exceeds %d bytes", limits.HTTPRequestBodyBytes)
			}
			run.script.Steps = []wiring.CitableStep{{Command: curl}, {Tool: "python", Args: map[string]any{"code": code}}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			promptAnsweringCards(t, session, "check native and Python upload refusal")
			var status int
			var nativeStop string
			err := run.h.DB.QueryRowContext(t.Context(), `SELECT p.status_code, p.stop_code
FROM invocation_programs p JOIN invocation_receipts r ON r.id = p.parent_receipt_id
WHERE r.session_id = ? AND r.tool_call_id = 'call-b'`, run.session).Scan(&status, &nativeStop)
			testutil.FailErr(t, "load settled curl refusal", err)
			native := session.outcome(t, "call-b")
			if native.Status != status || native.State != "rejected" || native.StopCode != nativeStop || native.Refusal == nil || native.Refusal.Code != nativeStop || !strings.Contains(native.Refusal.Feedback, reason) {
				t.Error("curl result lost the settled status, refusal code or body constraint")
			}
			res := lastPythonResponse(t, run)
			if status != 2 || nativeStop != "TOOL_ARGS_INVALID" || hits.Load() != 0 {
				t.Errorf("native exit=%d stop=%s receiver count=%d", status, nativeStop, hits.Load())
			}
			if res.Stop == nil || res.Stop.Code != policycode.ToolArgsInvalid {
				t.Fatal("Python lost its typed validation stop")
			}
			gotDestination, gotCause, found := strings.Cut(res.Stop.Reason, ": ")
			if !found || gotDestination != destination {
				t.Error("Python stop did not name the query-free destination")
			}
			if gotCause != reason {
				t.Error("Python stop changed the native validator reason")
			}
			var durable bool
			for _, line := range refusedRecordLines(t, "executions.jsonl") {
				var record pythonevidence.ExecutionRecord
				testutil.FailErr(t, "decode stored validation stop", json.Unmarshal(line, &record))
				if record.ExecutionID == res.ExecutionID && record.Stop != nil && record.Stop.Code == res.Stop.Code && record.Stop.Reason == res.Stop.Reason {
					durable = true
				}
			}
			if !durable {
				t.Error("durable stop differs from published refusal")
			}
			messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
			testutil.FailErr(t, "load Python refusal feedback", err)
			for _, m := range messages {
				if m.ToolResult == nil || m.ToolResult.ToolCallID != "call-c" {
					continue
				}
				for _, f := range m.ToolResult.Feedback {
					if f.Code == "TOOL_ARGS_INVALID" && f.Details["tool"] == "python" && f.Details["rejection_reason"] == res.Stop.Reason {
						return
					}
				}
			}
			t.Error("Python refusal feedback did not name python and its body constraint")
		})
	}
}
