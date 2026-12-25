package commands

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestCommandCurlRefusesProtectedRedirect(t *testing.T) {
	t.Run("same-origin", func(t *testing.T) {
		checkCurlProtectedRedirect(t, sinkSentinel, "/example?fixture="+sinkSentinel, false)
	})
	for _, tc := range malformedLocationCases {
		t.Run(tc.name, func(t *testing.T) { checkCurlProtectedRedirect(t, tc.value, tc.path+tc.query, true) })
	}
}

func checkCurlProtectedRedirect(t *testing.T, value, location string, other bool) {
	t.Helper()
	run, sess := newSecretSinkRun(t)
	put, err := run.h.Server.Admin.Capabilities.CheckpointActions.ManagedSecrets.Put(t.Context(), secretcap.PutRequest{ProjectID: sess.ProjectID, ChatSessionID: run.session, SessionID: run.session, OperationID: "curl-redirect", Name: "redirect fixture", Purpose: "request screening", Scope: secretcap.ScopeChat, Origin: secretcap.OriginGenerated, Value: value, Format: secretcap.FormatBase64URL, EntropyBits: 128})
	testutil.FailErr(t, "create native redirect fixture", err)
	ref := put.Metadata.Reference
	var first, followed atomic.Int32
	var receivers []*httptest.Server
	if other {
		second := pyhttpfixture.CountConnections(&followed)
		defer second.Close()
		receivers = append(receivers, second)
		location = second.URL + location
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			first.Add(1)
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
			return
		}
		followed.Add(1)
	}))
	defer server.Close()
	grantPythonReceiver(t, run, append(receivers, server)...)
	run.script.Steps = []wiring.CitableStep{{Command: "curl -sLiv -H 'X-Fixture: " + ref + "' " + server.URL + "/start"}}
	_, err = run.h.Sessions.Manager.Submissions.Prompt(t.Context(), run.session, "visit the fixture")
	testutil.FailErr(t, "prompt", err)
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read curl results", err)
	var retained bytes.Buffer
	for _, message := range messages {
		retained.WriteString(message.Content)
		retained.WriteByte(0)
	}
	checkGuestLifecycleSweep(t, value, "HTTP_REQUEST_FAILED", retained.Bytes())
	got := run.outcomes(t)
	if first.Load() != 1 || followed.Load() != 0 || len(got) != 1 || got[0].stopCode != "HTTP_REQUEST_FAILED" {
		t.Fatalf("initial requests=%d, followed requests=%d, outcomes=%d, want 1/0/1 with HTTP_REQUEST_FAILED", first.Load(), followed.Load(), len(got))
	}
}

func TestPythonManagedRedirectOnAdmittedRoute(t *testing.T) {
	var first, connections, requests atomic.Int32
	var guard atomic.Bool
	to := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, "ordinary redirect arrived")
	}))
	to.Config.SetKeepAlivesEnabled(false)
	to.Config.ConnState = func(conn net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
			if guard.Load() {
				_ = conn.Close()
			}
		}
	}
	to.Start()
	defer to.Close()
	from := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Add(1)
		value := "public-control"
		if guard.Load() {
			if r.Header.Get("X-Fixture") != sinkSentinel {
				t.Error("approved first receiver did not receive its fixture")
			}
			value = sinkSentinel
		}
		w.Header().Set("Location", to.URL+"/landed?bad=%zz&k="+fmt.Sprintf("%%%02X%s", value[0], value[1:]))
		w.WriteHeader(http.StatusFound)
	}))
	testutil.FailErr(t, "close unused first listener", from.Listener.Close())
	listener, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(to.Listener.Addr().(*net.TCPAddr).Port)))
	testutil.FailErr(t, "bind the admitted port at the other loopback origin", err)
	from.Listener = listener
	from.Start()
	defer from.Close()
	for _, tool := range []string{"python", "curl"} {
		for _, protected := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/protected=%v", tool, protected), func(t *testing.T) {
				guard.Store(protected)
				startFirst, startConnections, startRequests := first.Load(), connections.Load(), requests.Load()
				run, sess := newSecretSinkRun(t)
				if tool == "python" {
					requirePythonHTTPRuntime(t, run)
				}
				grantPythonReceiver(t, run, from)
				value := "public-control"
				if protected {
					value = run.generatedReference(t, sess, secretcap.ScopeChat)
				}
				if tool == "python" {
					const code = "import requests,sys\nr=requests.get(sys.argv[1],headers={'X-Fixture':sys.argv[2]})\nassert r.text=='ordinary redirect arrived' and len(r.history)==1\nprint('arrived')"
					run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{from.URL + "/start", value}}}}
				} else {
					run.script.Steps = []wiring.CitableStep{{Command: "curl -sL -H 'X-Fixture: " + value + "' " + from.URL + "/start"}}
				}
				session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir, project: sess.ProjectID}
				promptAnsweringCards(t, session, "visit the approved loopback route")
				wantVisits, wantStop := int32(1), ""
				if protected {
					wantVisits, wantStop = 0, "HTTP_REQUEST_FAILED"
				}
				if first.Load()-startFirst != 1 || connections.Load()-startConnections != wantVisits || requests.Load()-startRequests != wantVisits {
					t.Fatalf("first requests=%d, second connections=%d, second requests=%d", first.Load()-startFirst, connections.Load()-startConnections, requests.Load()-startRequests)
				}
				if tool == "python" {
					response := lastPythonResponse(t, run)
					if protected {
						if response.Stop == nil || response.Stop.Code.String() != wantStop || !slices.Equal(response.Stop.RedirectSecretReferences, []string{value}) {
							t.Fatal("the admitted route lost the protected Python stop")
						}
						assertPythonContainment(t, run, sinkSentinel, wantStop)
					} else if !response.CleanCompletion || strings.TrimSpace(response.Stdout) != "arrived" {
						t.Fatal("the ordinary Python redirect did not complete")
					}
				} else if got := run.outcomes(t); len(got) != 1 || got[0].stopCode != wantStop {
					t.Fatal("the curl outcome differs from the expected redirect decision")
				}
			})
		}
	}
}

// These controls contain no managed value. They identify the first independent
// refusal at the two-port geometry used by the malformed Location cases.
func TestPythonManagedRedirectTwoPortControls(t *testing.T) {
	for _, tc := range []struct{ name, tail, stop string }{
		{"after", "/landed?k=public&bad=%zz", "SANDBOX_TRY_LOOPBACK_CONNECT"},
		{"before", "/landed?bad=%zz&k=public", "SANDBOX_TRY_LOOPBACK_CONNECT"},
		{"path", "/bad%zz?k=public", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var accepted atomic.Int32
			to := pyhttpfixture.CountConnections(&accepted)
			defer to.Close()
			from := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", to.URL+tc.tail)
				w.WriteHeader(http.StatusFound)
			}))
			defer from.Close()
			run, _ := newSecretSinkRun(t)
			requirePythonHTTPRuntime(t, run)
			grantPythonReceiver(t, run, from, to)
			const code = "import requests,sys\ntry:\n requests.get(sys.argv[1])\nexcept requests.RequestException as e:\n print(type(e).__name__)"
			run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{from.URL}}}, {Command: "curl -sL " + from.URL}}
			session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
			promptAnsweringCards(t, session, "check the transport of an ordinary redirect")
			python := lastPythonResponse(t, run)
			curl := session.outcome(t, "call-c")
			var pythonStop string
			if python.Stop != nil {
				pythonStop = python.Stop.Code.String()
			}
			if accepted.Load() != 0 || curl.StopCode != tc.stop || pythonStop != tc.stop {
				t.Fatalf("second connections=%d, curl stop=%q status=%d, Python stop=%q", accepted.Load(), curl.StopCode, curl.Status, pythonStop)
			}
			if tc.stop == "" && (strings.TrimSpace(python.Stdout) != "RequestException" || curl.Status != 52) {
				t.Fatalf("generic transport failure: guest exception=%q curl status=%d", strings.TrimSpace(python.Stdout), curl.Status)
			}
		})
	}
}
