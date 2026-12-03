package commands

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func requirePythonHTTPRuntime(t *testing.T, run *secretSinkRun) *portablepython.Service {
	t.Helper()
	if svc := run.h.Commands.PortablePython(); svc != nil {
		return svc
	}
	if os.Getenv("PW_REQUIRE_NATIVE_QUAL") == "1" || os.Getenv("PW_PORTABLE_PYTHON_ENGINE_DIR") != "" || os.Getenv("PW_PORTABLE_PYTHON_IMAGE_DIR") != "" {
		t.Fatal("portable Python runtime required for staged tool qualification")
	}
	t.Skip("staged portable Python is unavailable")
	return nil
}

// Q1/Q2: before unification the Python client delivered to an ungranted port,
// required TLS on granted loopback, and refused ordinary Basic credentials.
func TestPythonNativeHTTPPortReview(t *testing.T) {
	for _, frontend := range []string{"python", "pytest", "curl"} {
		for _, grant := range []string{"exact", "none", "other", "approve once"} {
			t.Run(frontend+"/"+grant, func(t *testing.T) {
				run, _ := newSecretSinkRun(t)
				if grant == "none" {
					testutil.FailErr(t, "set strict posture for first contact", run.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
				}
				svc := requirePythonHTTPRuntime(t, run)
				var mu sync.Mutex
				hits := 0
				receiver := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					hits++
					mu.Unlock()
					io.WriteString(w, "reviewed")
				}))
				defer receiver.Close()
				svc.SetDefaultTLS(pyhttpfixture.TLS(receiver))
				run.seed(t, "ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: receiver.Certificate().Raw})))
				port := receiver.Listener.Addr().(*net.TCPAddr).Port
				switch grant {
				case "other":
					other := httptest.NewServer(http.NotFoundHandler())
					defer other.Close()
					port = other.Listener.Addr().(*net.TCPAddr).Port
					fallthrough
				case "exact":
					if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{uint16(port)}, "review", "fixture", nil) {
						t.Fatal("grant failed")
					}
				}
				code := "import requests\nassert requests.get(" + strconv.Quote(receiver.URL) + ").text=='reviewed'\nprint('http-complete')"
				step := wiring.CitableStep{Tool: "python", Args: map[string]any{"code": code}}
				if frontend == "curl" {
					step = wiring.CitableStep{Command: "curl -s --cacert ca.pem " + receiver.URL}
				}
				if frontend == "pytest" {
					run.seed(t, "test_http.py", "def test_http():\n    "+strings.ReplaceAll(code, "\n", "\n    "))
					step = wiring.CitableStep{Command: "pytest -s -q test_http.py"}
				}
				run.script.Steps = []wiring.CitableStep{step}
				s := &commandProgramSession{h: run.h, dir: run.dir, session: run.session}
				var opts []string
				if grant == "approve once" {
					opts = []string{"approve_loopback_connect_once"}
				} else if grant != "exact" {
					opts = []string{"decline"}
				}
				cards := promptAnsweringCards(t, s, "check loopback service", opts...)
				mu.Lock()
				got := hits
				mu.Unlock()
				if grant == "approve once" {
					plan := cards[0].ToolApproval.Plan
					if frontend == "python" && plan.Presentation.Tool != "python" {
						t.Fatalf("Python approval names tool %q", plan.Presentation.Tool)
					}
					if len(plan.Subject.Targets) != 1 || fmt.Sprint(plan.Subject.Targets[0].Details["connect_ports"]) != fmt.Sprintf("[%d]", port) {
						t.Fatal("approved port differs from receiver")
					}
				}
				if grant == "exact" || grant == "approve once" {
					if got != 1 {
						t.Fatalf("received %d requests, want 1", got)
					}
					if frontend == "python" {
						resp := lastPythonResponse(t, run)
						if !resp.CleanCompletion || strings.TrimSpace(resp.Stdout) != "http-complete" {
							t.Fatalf("Python exit=%d, stop=%v", resp.ExitCode, resp.Stop)
						}
					}
				} else {
					if got != 0 || len(cards) != 1 || cards[0].ToolApproval.Plan.Subject.Kind != wire.ApprovalSubjectKindLoopbackConnect {
						t.Fatalf("hits=%d cards=%d", got, len(cards))
					}
					targets := cards[0].ToolApproval.Plan.Subject.Targets
					if len(targets) != 1 || fmt.Sprint(targets[0].Details["connect_ports"]) != fmt.Sprintf("[%d]", receiver.Listener.Addr().(*net.TCPAddr).Port) {
						t.Fatal("card targeted a different listener")
					}
					if frontend != "python" {
						outcomes := run.outcomes(t)
						if len(outcomes) != 1 || outcomes[0].stopCode != "SANDBOX_LOOPBACK_CONNECT_DENIED" {
							t.Fatalf("declined %s outcomes=%v", frontend, outcomes)
						}
					} else {
						resp := lastPythonResponse(t, run)
						if resp.Stop == nil || resp.Stop.Code != "SANDBOX_LOOPBACK_CONNECT_DENIED" {
							t.Fatalf("wrong stop: %v", resp.Stop)
						}
					}
				}
			})
		}
	}
}

func lastPythonResponse(t *testing.T, run *secretSinkRun) portablepython.ToolResponse {
	t.Helper()
	messages, err := run.h.Store.Transcript.GetMessages(t.Context(), run.session)
	testutil.FailErr(t, "read transcript", err)
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != wire.MessageRoleTool {
			continue
		}
		body := messages[i].Content
		if pos := strings.IndexByte(body, '{'); pos >= 0 {
			var res portablepython.ToolResponse
			if json.NewDecoder(strings.NewReader(body[pos:])).Decode(&res) == nil && res.ExecutionID != "" {
				return res
			}
		}
	}
	t.Fatal("missing Python response")
	return portablepython.ToolResponse{}
}

// V5/Q3: the host alone decides which redirects to follow. The old Python
// client followed allow_redirects=False and replayed other origin headers.
func TestPythonNativeHTTPRedirects(t *testing.T) {
	for _, route := range []struct {
		status   int
		samePort bool
	}{{302, false}, {302, true}, {307, false}, {308, false}} {
		status := route.status
		for _, follow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d/follow=%v/same-port=%v", status, follow, route.samePort), func(t *testing.T) {
				run, _ := newSecretSinkRun(t)
				requirePythonHTTPRuntime(t, run)
				type observation struct{ method, header, body string }
				observed := make(chan observation, 3)
				to := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, _ := io.ReadAll(r.Body)
					observed <- observation{r.Method, r.Header.Get("X-Api-Key"), string(b)}
					io.WriteString(w, "arrived")
				}))
				defer to.Close()
				first := make(chan observation, 4)
				from := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					b, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error("failed to read first-hop body")
						return
					}
					first <- observation{r.Method, r.Header.Get("X-Api-Key"), string(b)}
					http.Redirect(w, r, to.URL+"/final", status)
				}))
				if route.samePort {
					_ = from.Listener.Close()
					listener, err := net.Listen("tcp6", net.JoinHostPort("::1", strconv.Itoa(to.Listener.Addr().(*net.TCPAddr).Port)))
					testutil.FailErr(t, "open distinct listener on the same port", err)
					from.Listener = listener
				}
				from.Start()
				defer from.Close()
				ports := []uint16{uint16(from.Listener.Addr().(*net.TCPAddr).Port), uint16(to.Listener.Addr().(*net.TCPAddr).Port)}
				if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, ports, "redirect", "fixture", nil) {
					t.Fatal("grant failed")
				}
				code := fmt.Sprintf("import requests\nr=requests.post(%q,headers={'X-Api-Key':'fixture'},data='payload',allow_redirects=%s)\nprint(r.status_code,len(r.history))", from.URL, map[bool]string{true: "True", false: "False"}[follow])
				if follow && status != http.StatusFound {
					code = fmt.Sprintf("import requests\ntry:\n requests.post(%q,headers={'X-Api-Key':'fixture'},data='payload')\nexcept requests.RequestException:\n print('refused redirect')\nelse:\n raise AssertionError('replayed cross-origin body')", from.URL)
				}
				if !follow {
					code += fmt.Sprintf("\nassert r.headers['Location']==%q", to.URL+"/final")
				}
				curl := "curl -s -H 'X-Api-Key: fixture' -d payload "
				if follow {
					curl += "-L "
				}
				run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: curl + from.URL}}
				session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
				promptAnsweringCards(t, session, "check redirect from Python and curl")
				curlResult := session.outcome(t, "call-c")
				res := lastPythonResponse(t, run)
				outcomes := run.outcomes(t)
				if len(outcomes) != 1 {
					t.Fatalf("expected one curl outcome, got %v", outcomes)
				}
				if len(first) != 2 {
					t.Fatalf("first-hop POST count = %d, want one per frontend", len(first))
				}
				for range 2 {
					if got := <-first; got != (observation{"POST", "fixture", "payload"}) {
						t.Fatalf("unexpected first-hop request: %+v", got)
					}
				}
				if follow && (status == 307 || status == 308) {
					scope := pythonevidence.ViewerScope{Role: pythonevidence.RoleCoordinator, SessionID: run.session, Actor: "agent", View: "workspace"}
					svc := requirePythonHTTPRuntime(t, run)
					admissions, err := svc.PersistedAdmissionsForExecution(res.ExecutionID, scope)
					testutil.FailErr(t, "read first-hop durable admission", err)
					n := 0
					for _, a := range admissions {
						if a.Record.Operation == "http.request" {
							n++
							if a.Record.Outcome == nil || a.Record.Outcome.BytesTransferred != int64(len("payload")) {
								t.Fatalf("first-hop persisted outcome = %+v", a.Record.Outcome)
							}
						}
					}
					if n != 1 {
						t.Fatalf("first-hop durable admissions = %d, want 1", n)
					}
				}
				if !follow {
					if !res.CleanCompletion || strings.TrimSpace(res.Stdout) != fmt.Sprintf("%d 0", status) || len(observed) != 0 || outcomes[0].stopCode != "" {
						t.Fatalf("unexpected redirect: exit=%d hits=%d curl=%v", res.ExitCode, len(observed), outcomes)
					}
					return
				}
				if status == 302 && !route.samePort {
					if res.Stop == nil || res.Stop.Code != "SANDBOX_TRY_LOOPBACK_CONNECT" || res.Stop.Port != uint16(to.Listener.Addr().(*net.TCPAddr).Port) || curlResult.StopCode != "SANDBOX_TRY_LOOPBACK_CONNECT" || len(observed) != 0 {
						t.Fatalf("cross-port stop: python=%v curl=%s hits=%d", res.Stop, curlResult.StopCode, len(observed))
					}
					run.script.Steps = append(run.script.Steps,
						wiring.CitableStep{Tool: "python", Args: map[string]any{"code": fmt.Sprintf("import requests; assert requests.get(%q).text=='arrived'", to.URL+"/final")}},
						wiring.CitableStep{Command: "curl -s " + to.URL + "/final"})
					promptAnsweringCards(t, session, "request the redirect target directly from Python and curl")
					next := lastPythonResponse(t, run)
					directCurl := session.outcome(t, "call-e")
					if !next.CleanCompletion || next.ExitCode != 0 || directCurl.Status != 0 || len(observed) != 2 {
						t.Fatalf("direct follow-up: Python exit=%d, curl exit=%d, hits=%d", next.ExitCode, directCurl.Status, len(observed))
					}
					return
				}
				if status != 302 {
					if !res.CleanCompletion || strings.TrimSpace(res.Stdout) != "refused redirect" || curlResult.Status == 0 || curlResult.StopCode != "" || len(observed) != 0 {
						t.Fatalf("stop=%v hits=%d curl=%v", res.Stop, len(observed), outcomes)
					}
					return
				}
				if len(observed) != 2 || <-observed != (observation{method: "GET"}) || <-observed != (observation{method: "GET"}) || strings.TrimSpace(res.Stdout) != "200 1" || outcomes[0].stopCode != "" {
					t.Fatalf("302 parity: pending receiver observations=%d python-exit=%d history=%q curl-status=%d curl-stop=%s", len(observed), res.ExitCode, strings.TrimSpace(res.Stdout), curlResult.Status, curlResult.StopCode)
				}
			})
		}
	}
}

func TestPythonAndCurlReplaySameOrigin307(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var hops atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != "POST" || string(body) != "payload" {
			t.Error("same-origin replay changed method or body")
		}
		hops.Add(1)
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
			return
		}
		io.WriteString(w, "replayed")
	}))
	defer receiver.Close()
	port := uint16(receiver.Listener.Addr().(*net.TCPAddr).Port)
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "replay", "fixture", nil) {
		t.Fatal("grant failed")
	}
	url := receiver.URL + "/start"
	code := fmt.Sprintf("import requests\ns=requests.Session()\nr=s.post(%q,data='payload',allow_redirects=False)\nassert r.status_code==307 and r.next is not None\nassert s.send(r.next).text=='replayed'\nr=s.post(%q,data='payload')\nassert len(r.history)==1 and r.text=='replayed'", url, url)
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s -L -d payload " + url}}
	promptAnsweringCards(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir}, "replay same origin")
	res := lastPythonResponse(t, run)
	outcomes := run.outcomes(t)
	if !res.CleanCompletion || res.ExitCode != 0 || len(outcomes) != 1 || outcomes[0].stopCode != "" || hops.Load() != 6 {
		t.Fatalf("replay: Python exit=%d curl=%v hops=%d", res.ExitCode, outcomes, hops.Load())
	}
}

func firstContactReceiver(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	addresses, err := net.InterfaceAddrs()
	testutil.FailErr(t, "enumerate local addresses", err)
	var endpoint net.Listener
	for _, addr := range addresses {
		ip, _, err := net.ParseCIDR(addr.String())
		if err != nil || ip.To4() == nil || !ip.IsGlobalUnicast() {
			continue
		}
		endpoint, err = net.Listen("tcp4", net.JoinHostPort(ip.String(), "0"))
		testutil.FailErr(t, "bind local first-contact receiver", err)
		break
	}
	if endpoint == nil {
		t.Fatal("native first-contact qualification requires a non-loopback IPv4 interface, as provided by the hosted runners")
	}
	requests := new(atomic.Int32)
	receiver := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { requests.Add(1); w.WriteHeader(http.StatusNoContent) }))
	testutil.FailErr(t, "release default test listener", receiver.Listener.Close())
	receiver.Listener = endpoint
	receiver.Start()
	t.Cleanup(receiver.Close)
	return receiver, requests
}

func TestPythonStrictFirstContactNamesTheInvokingTool(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	testutil.FailErr(t, "set strict egress posture", run.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	receiver, requests := firstContactReceiver(t)
	const code = "import requests,sys\ntry:\n requests.get(sys.argv[1])\nexcept Exception:\n print('except-ran',flush=True)\nfinally:\n print('finally-ran',flush=True)"
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code, "args": []any{receiver.URL + "/first"}}}}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	cards := promptAnsweringCards(t, session, "review this first contact", "decline")
	plan := cards[0].ToolApproval.Plan
	if plan.Presentation.Tool != "python" || plan.Presentation.Command != "Python HTTP GET" || !strings.Contains(cardText(t, cards[0]), receiver.Listener.Addr().(*net.TCPAddr).IP.String()) {
		t.Fatalf("first contact presentation: tool=%q command=%q", plan.Presentation.Tool, plan.Presentation.Command)
	}
	response := lastPythonResponse(t, run)
	if response.Stop == nil || response.Stop.Code != "HTTP_REQUEST_HOST_DENIED" || response.Stdout != "" || requests.Load() != 0 {
		t.Fatal("first contact decline did not terminate the Python call once")
	}
}

func TestPythonStrictFirstContactOncePerCall(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	testutil.FailErr(t, "set strict posture", run.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	receiver, hits := firstContactReceiver(t)
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	code := fmt.Sprintf("import requests\nfor _ in range(3):\n assert requests.get(%q).status_code == 204", receiver.URL)
	for i := 1; i <= 2; i++ {
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Tool: "python", Args: map[string]any{"code": code}})
		promptAnsweringCards(t, session, fmt.Sprintf("contact the receiver in call %d", i), "approve_current_action")
		res := lastPythonResponse(t, run)
		if !res.CleanCompletion || res.ExitCode != 0 || hits.Load() != int32(i*3) {
			t.Fatalf("call %d: exit=%d receiver requests=%d", i, res.ExitCode, hits.Load())
		}
	}
}

func TestPythonAndCurlHostOverrideOnDeclinedFirstContact(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	testutil.FailErr(t, "set strict posture", run.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	receiver, hits := firstContactReceiver(t)
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	code := fmt.Sprintf("import requests\nrequests.get(%q, headers={'Host':'virtual.example'})", receiver.URL)
	run.script.Steps = []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s -H 'Host: virtual.example' " + receiver.URL}}
	promptAnsweringCards(t, session, "decline the route for Python and curl", "decline", "decline")
	res := lastPythonResponse(t, run)
	curl := run.outcomes(t)
	if res.Stop == nil || res.Stop.Code != "HTTP_REQUEST_HOST_DENIED" || len(curl) != 1 || curl[0].stopCode != "HTTP_REQUEST_HOST_DENIED" || hits.Load() != 0 {
		t.Fatalf("declined route: Python stop=%v curl=%v receiver requests=%d", res.Stop, curl, hits.Load())
	}
}
