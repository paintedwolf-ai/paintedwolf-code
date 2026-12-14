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
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonSecretRefusalRendersRequestPosition(t *testing.T) {
	for _, tool := range []string{"python", "pytest"} {
		t.Run(tool, func(t *testing.T) {
			var fixture *secretSinkRun
			result, _ := runWithCreatedSecret(t, "service password", "SERVICE_PASS", secretcap.ScopeChat, func(_ secretcap.Metadata, target string, run *secretSinkRun) []wiring.CitableStep {
				fixture = run
				requirePythonSecretGuest(t, run)
				code := fmt.Sprintf(`import os, requests
def test_request():
    requests.get(%q, params={"credential": os.environ["SERVICE_PASS"]})
`, target)
				if tool == "pytest" {
					run.seed(t, "test_refused_request.py", code)
					return []wiring.CitableStep{{Command: "pytest -q test_refused_request.py"}}
				}
				return []wiring.CitableStep{pythonCall(code + "\ntest_request()")}
			})
			if result.sentinelLeaks || len(result.seen) != 0 || len(result.toolText) != 1 {
				t.Fatal("refused request must retain the credential with a single result")
			}
			refusal := fixture.h.SettledCommandOutcome(t, fixture.session, result.toolText[0]).Refusal
			if refusal == nil || refusal.Code != "SECRET_REFERENCE_OUTSIDE_SINK" || refusal.Details["secret_request_position"] != "url" || refusal.Details["python_guest"] != true || refusal.Feedback == "" {
				t.Error("missing URL refusal or guest provenance")
			}
		})
	}
}

func TestPythonSecretRefusalReadoutsAtBothEntries(t *testing.T) {
	for _, probe := range []struct{ name, code string }{
		{"revoked", "SECRET_REFERENCE_REVOKED"},
		{"screen", "OUTBOUND_SECRET_SCREEN_FAILED"},
		{"unmatched", "COMMAND_EFFECT_NOT_ALLOWED"},
	} {
		for _, tool := range []string{"python", "pytest"} {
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
				step := pythonFile(t, run, code+"test_request()")
				if tool == "pytest" {
					run.seed(t, "test_refusal.py", code)
					step = wiring.CitableStep{Command: "pytest -q test_refusal.py"}
				}
				out := runRecordSteps(t, run, step)[0]
				refusal := run.h.SettledCommandOutcome(t, run.session, out.Content).Refusal
				if calls.Load() != 0 || refusal == nil || refusal.Code != probe.code || refusal.Details["python_guest"] != true || refusal.Feedback == "" {
					t.Fatalf("expected a %s guest refusal with zero deliveries, calls=%d", probe.code, calls.Load())
				}
				if probe.name == "unmatched" {
					if refusal.Details["python_invalid_prepared_url"] != true {
						t.Error("malformed URL lacks its typed cause")
					}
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
	result := runRecordSteps(t, run, pythonCall(code))[0]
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
	result := runRecordSteps(t, run, pythonCall(code, server.URL, fmt.Sprint(server.Listener.Addr().(*net.TCPAddr).Port)))[0]
	for _, marker := range []string{"urllib-unavailable", "socket-unavailable"} {
		if !strings.Contains(result.Content, marker) {
			t.Errorf("Python result omitted %q", marker)
		}
	}
	if connections.Load() != 0 {
		t.Error("the unmediated standard-library client connected to the recipient")
	}
}
