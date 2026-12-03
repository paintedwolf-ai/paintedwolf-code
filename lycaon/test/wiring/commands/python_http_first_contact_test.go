package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testsetup/dns"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

// The fixture serves the reviewed destination inside the proxy, without an
// external connection. This exercises the public route on private CI subnets.
func firstContactProxy(t *testing.T, expectOverride bool) *atomic.Int32 {
	t.Helper()
	isFixtureHost := func(host string) bool {
		return host == "first.python.invalid" || host == "second.python.invalid" || host == "curl.python.invalid"
	}
	const address = "93.184.216.34"
	hits := new(atomic.Int32)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != address+":80" {
			t.Error("unexpected fixture proxy destination")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Errorf("open fixture tunnel: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		if _, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			t.Errorf("acknowledge fixture tunnel: %v", err)
			return
		}
		request, err := http.ReadRequest(rw.Reader)
		if err != nil {
			t.Errorf("read tunneled request: %v", err)
			return
		}
		defer func() { _ = request.Body.Close() }()
		validHost := isFixtureHost(request.Host)
		if expectOverride {
			validHost = request.Host == "virtual.example"
		}
		if request.Method != http.MethodGet || !validHost {
			t.Error("unexpected request in fixture tunnel")
			return
		}
		hits.Add(1)
		_, err = io.WriteString(conn, "HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n")
		if err != nil {
			t.Errorf("answer tunneled request: %v", err)
		}
	}))
	t.Cleanup(proxy.Close)
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("NO_PROXY", "localhost,127.0.0.1,::1")
	dns.Install(t, func(name string) []netip.Addr {
		if isFixtureHost(name) {
			return []netip.Addr{netip.MustParseAddr(address)}
		}
		return nil
	})
	return hits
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
	receiver := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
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
	hits := firstContactProxy(t, false)
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	call := func(host string, want int32, answers ...string) {
		t.Helper()
		code := fmt.Sprintf("import requests\nfor _ in range(3):\n assert requests.get(%q).status_code == 204", "http://"+host)
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Tool: "python", Args: map[string]any{"code": code}})
		promptAnsweringCards(t, session, fmt.Sprintf("make the next three requests to %s", host), answers...)
		res := lastPythonResponse(t, run)
		if !res.CleanCompletion || res.ExitCode != 0 || hits.Load() != want {
			t.Fatalf("exit=%d requests=%d want=%d", res.ExitCode, hits.Load(), want)
		}
	}
	const once = "approve_current_action"
	call("first.python.invalid", 3, once)
	// A reviewed first contact is familiar to the next call in this chat.
	call("first.python.invalid", 6)
	call("second.python.invalid", 9, once)
	// A host rule continues to require a decision for every new action.
	rule := settings.ApprovalRule{Category: settings.ApprovalCategoryHost, Pattern: "first.python.invalid", Effect: settings.ApprovalEffectAsk}
	testutil.FailErr(t, "require review on each action", run.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict, Rules: []settings.ApprovalRule{rule}}))
	call("first.python.invalid", 12, once)
	call("first.python.invalid", 15, once)
	// Native curl reaches a new host under the same posture and proxy fixture.
	for i := 0; i < 2; i++ {
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "curl -s http://curl.python.invalid"})
		var answers []string
		if i == 0 {
			answers = []string{once}
		}
		promptAnsweringCards(t, session, "make the next native request", answers...)
		if hits.Load() != int32(16+i) {
			t.Fatalf("native curl call %d receiver requests=%d", i+1, hits.Load())
		}
	}
}

func TestPythonAndCurlHostOverrideOnDeclinedFirstContact(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	testutil.FailErr(t, "set strict posture", run.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	hits := firstContactProxy(t, true)
	const endpoint = "http://first.python.invalid"
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	code := fmt.Sprintf("import requests\nrequests.get(%q, headers={'Host':'virtual.example'})", endpoint)
	steps := []wiring.CitableStep{{Tool: "python", Args: map[string]any{"code": code}}, {Command: "curl -s -H 'Host: virtual.example' " + endpoint}}
	run.script.Steps = steps
	cards := promptReviewingCards(t, session, "decline the route for Python and curl", func(_ int, _ wire.CheckpointEvent) string { return "decline" })
	res := lastPythonResponse(t, run)
	curl := session.outcome(t, "call-c")
	if res.Stop == nil || res.Stop.Code != "HTTP_REQUEST_HOST_DENIED" || len(cards) == 0 || curl.Status != 7 || curl.StopCode != "HTTP_REQUEST_HOST_DENIED" || hits.Load() != 0 {
		t.Fatalf("declined route: Python stop=%v curl exit=%d stop=%s receiver requests=%d", res.Stop, curl.Status, curl.StopCode, hits.Load())
	}
	// A rejected route persists for this chat. Use a fresh chat to observe a
	// first-contact card from curl itself rather than the previous Python denial.
	native, _ := newSecretSinkRun(t)
	testutil.FailErr(t, "set strict native posture", native.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	native.script.Steps = []wiring.CitableStep{steps[1]}
	nativeSession := &commandProgramSession{h: native.h, session: native.session, dir: native.dir}
	nativeCards := promptReviewingCards(t, nativeSession, "decline native first contact", func(_ int, _ wire.CheckpointEvent) string { return "decline" })
	if len(nativeCards) != 1 || nativeSession.outcome(t, "call-b").Status != 7 || hits.Load() != 0 {
		t.Fatal("native first-contact refusal did not stop the request")
	}
	if len(cards) != 1 {
		t.Fatalf("expected one Python first-contact review, got %d", len(cards))
	}
	for i, card := range []wire.CheckpointEvent{cards[0], nativeCards[0]} {
		text := cardText(t, card)
		plan := card.ToolApproval.Plan
		if plan.Presentation.Gate != wire.GateFirstHost || !strings.Contains(text, "first.python.invalid") {
			t.Fatal("first-contact card did not identify the reviewed route")
		}
		if i == 0 && (plan.Presentation.Command != "Python HTTP GET" || strings.Contains(text, "virtual.example")) {
			t.Fatal("Python first-contact attribution did not preserve the method and destination projection")
		}
		if i == 1 && !strings.Contains(plan.Presentation.Command, "Host: virtual.example") {
			t.Fatal("native first-contact card omitted the explicitly submitted curl override")
		}
	}
	// Issue the identical tool arguments to a new chat and approve the route.
	// Both requests must deliver the override checked by the receiver.
	approved, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, approved)
	testutil.FailErr(t, "set strict posture for approved route", approved.h.Server.Admin.Settings.Service.Approvals.PutGlobal(settings.ApprovalConfig{Posture: gate.PostureStrict}))
	approved.script.Steps = steps
	allowed := &commandProgramSession{h: approved.h, session: approved.session, dir: approved.dir}
	granted := promptReviewingCards(t, allowed, "approve the same requests", func(_ int, _ wire.CheckpointEvent) string { return "approve_current_action" })
	if len(granted) == 0 || !lastPythonResponse(t, approved).CleanCompletion || allowed.outcome(t, "call-c").Status != 0 || hits.Load() != 2 {
		t.Fatalf("approved cards=%d python completed=%t curl status=%d receiver hits=%d", len(granted), lastPythonResponse(t, approved).CleanCompletion, allowed.outcome(t, "call-c").Status, hits.Load())
	}

}
