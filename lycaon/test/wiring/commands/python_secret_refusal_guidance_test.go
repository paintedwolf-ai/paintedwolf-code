package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolpresentation"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonSecretRefusalRendersRequestPosition(t *testing.T) {
	for _, tool := range []string{"python", "command"} {
		t.Run(tool, func(t *testing.T) {
			result, _ := runWithCreatedSecret(t, "service password", "SERVICE_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, target string, run *secretSinkRun) []wiring.CitableStep {
				requirePythonSecretGuest(t, run)
				code := fmt.Sprintf(`import os, requests
def test_request():
    requests.get(%q, params={"credential": os.environ["SERVICE_PASS"]})
`, target)
				if tool == "command" {
					run.seed(t, "test_refused_request.py", code)
					return []wiring.CitableStep{{Command: "pytest -q test_refused_request.py"}}
				}
				return []wiring.CitableStep{pythonCall(code + "\ntest_request()")}
			})
			text := strings.Join(result.toolText, "\n")
			if result.sentinelLeaks || len(result.seen) != 0 {
				t.Fatal("refused request did not contain the credential")
			}
			for _, want := range []string{"SECRET_REFERENCE_OUTSIDE_SINK", "in the request URL, its query, or its Host override", "Move the credential to a header value or the request body."} {
				if !strings.Contains(text, want) {
					t.Errorf("tool result omitted %q", want)
				}
			}
		})
	}
}

func requireCommandRefusal(t *testing.T, out *api.ToolResult, code string) map[string]any {
	t.Helper()
	_, body := hostmarker.SplitEvidenceHandleTag(out.Content)
	result, suffix, ok := toolpresentation.DecodeCommandResult(body, out.CommandProgram)
	if !ok || result.Refusal == nil || result.Refusal.Code != code || strings.TrimSpace(result.Refusal.Feedback) == "" {
		t.Fatalf("expected a receipt-bound refusal for %s", code)
	}
	requireRefusalAdvisories(t, out, code, suffix)
	var details map[string]any
	testutil.FailErr(t, "decode command refusal details", json.Unmarshal(result.Refusal.Details, &details))
	return details
}

func requireRefusalAdvisories(t *testing.T, out *api.ToolResult, refusal, suffix string) {
	t.Helper()
	pending := map[string]bool{}
	for _, fb := range out.Feedback {
		if fb.Code != refusal {
			pending[fb.Code] = true
		}
	}
	// Round-trip each banner with the host renderer and its persisted code.
	remaining := strings.TrimSpace(suffix)
	for remaining != "" {
		frame, tail, more := strings.Cut(remaining, "\n"+hostmarker.GuidanceBlockOpen)
		frame = strings.TrimSpace(frame)
		lines := strings.Split(frame, "\n")
		if len(lines) < 3 || strings.Count(frame, "\n"+hostmarker.CodeLine) != 1 {
			t.Fatal("malformed advisory after command result")
		}
		code := strings.TrimPrefix(lines[len(lines)-1], hostmarker.CodeLine+" ")
		message := strings.Join(lines[1:len(lines)-1], "\n")
		if !pending[code] || guidance.AppendOutputBanner("", code, message) != frame {
			t.Fatal("unbound or malformed command advisory")
		}
		delete(pending, code)
		if !more {
			break
		}
		remaining = hostmarker.GuidanceBlockOpen + tail
	}
	if len(pending) != 0 {
		t.Fatalf("%d recorded advisories missing after command refusal", len(pending))
	}
}

func TestPythonSecretRefusalReadoutsAtBothEntries(t *testing.T) {
	for _, probe := range []struct{ name, code string }{
		{"revoked", "SECRET_REFERENCE_REVOKED"},
		{"screen", "OUTBOUND_SECRET_SCREEN_FAILED"},
		{"unmatched", "COMMAND_EFFECT_NOT_ALLOWED"},
	} {
		for _, tool := range []string{"python", "command"} {
			t.Run(probe.name+"/"+tool, func(t *testing.T) {
				run, sess := newSecretSinkRun(t)
				requirePythonHTTPRuntime(t, run)
				var calls atomic.Int32
				receiver := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
				defer receiver.Close()
				grantPythonReceiver(t, run, receiver)
				var statement string
				switch probe.name {
				case "unmatched":
					statement = fmt.Sprintf("r = requests.Request('GET', %q).prepare()\n    r.url += '/100%%'\n    requests.Session().send(r)", receiver.URL)
				default:
					var ref string
					if probe.name == "revoked" {
						ref = run.generatedReference(t, sess, secretcap.ScopeChat)
						_, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.RevokeByAgent(t.Context(), sess.ProjectID, sess.ID, ref)
						testutil.FailErr(t, "revoke fixture", err)
					} else {
						ref = run.suppliedReference(t, sess)
					}
					statement = fmt.Sprintf("requests.get(%q, headers={'X-Api-Key': %q})", receiver.URL, ref)
				}
				code := "import requests\ndef test_request():\n    " + statement + "\n"
				step := pythonCall(code + "test_request()")
				if tool == "command" {
					run.seed(t, "test_refusal.py", code)
					step = wiring.CitableStep{Command: "pytest -q test_refusal.py"}
				}
				out := runRecordSteps(t, run, step)[0]
				var details map[string]any
				matches := 0
				for _, fb := range out.Feedback {
					if fb.Code == probe.code {
						matches++
						details = fb.Details
					}
				}
				if calls.Load() != 0 || matches != 1 || !strings.Contains(out.Content, hostmarker.CodeLine+" "+probe.code) {
					t.Fatalf("expected one %s refusal with zero deliveries, got refusals=%d calls=%d", probe.code, matches, calls.Load())
				}
				if tool == "command" {
					details = requireCommandRefusal(t, out, probe.code)
				}
				invalidURL := probe.name == "unmatched"
				if details["python_guest"] != true || (details["python_invalid_prepared_url"] == true) != invalidURL || (details["python_http_request"] == true) == invalidURL {
					t.Fatalf("unexpected refusal facts for %s", probe.code)
				}
				if invalidURL {
					log, err := os.ReadFile(filepath.Join(os.Getenv("LYCAON_CONFIG_DIR"), "portable-python", "receipts", "admissions.jsonl"))
					testutil.FailErr(t, "read persisted admissions", err)
					for _, line := range bytes.Split(bytes.TrimSpace(log), []byte{'\n'}) {
						var admission pythonevidence.LedgerAdmission
						testutil.FailErr(t, "decode persisted admission", json.Unmarshal(line, &admission))
						if admission.Record.Operation == "http.request" {
							t.Error("malformed request acquired an HTTP admission")
						}
					}

				}
			})
		}
	}
}

func TestPythonClosedConnectionTracebackNamesRecipientAndPath(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	testutil.FailErr(t, "reserve refused connection port", err)
	address := listener.Addr().(*net.TCPAddr)
	testutil.FailErr(t, "close refused connection port", listener.Close())
	if !grantLoopbackConnect(run.h, run.session, []uint16{uint16(address.Port)}, uuid.NewString()) {
		t.Fatal("closed connection port was not granted")
	}
	recipient := "http://" + address.String() + "/health"
	code := fmt.Sprintf("import requests\nurl = %q\nrequests.get(url)", recipient+"?trace=omitted-query")
	result := runRecordSteps(t, run, recordScript(code))[0]
	for _, want := range []string{"Traceback", "RequestException", recipient} {
		if !strings.Contains(result.Content, want) {
			t.Errorf("closed connection result omitted %q", want)
		}
	}
	if strings.Contains(result.Content, "omitted-query") {
		t.Error("closed connection traceback retained the request query")
	}
}

func TestPythonStandardLibraryNetworkClientsRemainUnavailable(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()
	grantPythonReceiver(t, run, server)
	const code = `import sys
url, port = sys.argv[1:]
try:
    from urllib.request import urlopen
    urlopen(url).close()
except (ImportError, AttributeError, NotImplementedError, OSError):
    print("urllib-unavailable")
else:
    raise AssertionError("urllib unexpectedly opened a connection")
try:
    from socket import create_connection
    create_connection(("127.0.0.1", int(port))).close()
except (ImportError, AttributeError, NotImplementedError, OSError):
    print("socket-unavailable")
else:
    raise AssertionError("socket unexpectedly opened a connection")`
	result := runRecordSteps(t, run, wiring.CitableStep{Tool: "python", Args: map[string]any{
		"code": code, "args": []any{server.URL, fmt.Sprint(server.Listener.Addr().(*net.TCPAddr).Port)},
	}})[0]
	for _, marker := range []string{"urllib-unavailable", "socket-unavailable"} {
		if !strings.Contains(result.Content, marker) {
			t.Errorf("Python result omitted %q", marker)
		}
	}
	if connections.Load() != 0 {
		t.Error("the unmediated standard-library client connected to the recipient")
	}
}
