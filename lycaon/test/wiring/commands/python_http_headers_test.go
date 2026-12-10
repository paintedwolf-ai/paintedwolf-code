package commands

import (
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonAndCurlNativeHeaderReview(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	svc := requirePythonHTTPRuntime(t, run)
	var mu sync.Mutex
	hits := map[string]int{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/override":
			if r.Host != "other.example" {
				t.Error("reviewed Host override was not sent")
			}
		case "/basic":
			user, pass, ok := r.BasicAuth()
			if !ok || user != "admin" || pass != "test-password" {
				t.Error("Basic authentication did not arrive")
			}
		case "/cookie":
			if r.Header.Get("Cookie") != "session=plain" {
				t.Error("cookie did not arrive")
			}
		case "/status":
			w.WriteHeader(http.StatusTeapot)
		}
		io.WriteString(w, "reviewed")
	}))
	defer server.Close()
	svc.SetDefaultTLS(pyhttpfixture.TLS(server))
	run.seed(t, "ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	port := uint16(server.Listener.Addr().(*net.TCPAddr).Port)
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "headers", "fixture", nil) {
		t.Fatal("grant failed")
	}
	py := func(code string) wiring.CitableStep {
		return wiring.CitableStep{Tool: "python", Args: map[string]any{"code": fmt.Sprintf("import requests\nurl=%q\n", server.URL) + code}}
	}
	curl := func(args, path string) wiring.CitableStep {
		return wiring.CitableStep{Command: "curl -s --cacert ca.pem " + args + " " + server.URL + path}
	}
	run.script.Steps = []wiring.CitableStep{
		py("assert requests.get(url+'/basic',auth=('admin','test-password')).text=='reviewed'\nassert requests.get(url+'/cookie',headers={'Cookie':'session=plain'}).text=='reviewed'\nassert requests.get(url+'/status').status_code==418\nassert requests.get(url+'/plain').text=='reviewed'"),
		curl("-u admin:test-password", "/basic"), curl("-H 'Cookie: session=plain'", "/cookie"), curl("", "/status"), curl("", "/plain"),
		py("assert requests.get(url+'/override',headers={'Host':'other.example'}).status_code==200"), curl("-H 'Host: other.example'", "/override"),
		py("requests.get(url+'/reserved',headers={'Upgrade':'other'})"), curl("-H 'Upgrade: other'", "/reserved"),
	}
	promptReviewingCards(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir}, "compare header and status handling", func(_ int, card wire.CheckpointEvent) string {
		if card.ToolApproval.Plan.Subject.Kind != wire.ApprovalSubjectKind("secret") {
			t.Fatalf("unexpected card kind %s", card.ToolApproval.Plan.Subject.Kind)
		}
		return "send_unchanged"
	})
	result := lastPythonResponse(t, run)
	outcomes := run.outcomes(t)
	if result.Stop == nil || result.Stop.Code != policycode.HttpRequestHeaderControlled || result.Stop.ControlledHeader != "Upgrade" || len(outcomes) != 6 || outcomes[5].stopCode != "HTTP_REQUEST_HEADER_CONTROLLED" {
		t.Fatalf("reserved header: python=%v curl=%v", result.Stop, outcomes)
	}
	for _, outcome := range outcomes[:5] {
		if outcome.stopCode != "" {
			t.Fatalf("curl stopped: %v", outcome)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/basic", "/cookie", "/status", "/plain", "/override"} {
		if hits[path] != 2 {
			t.Errorf("%s received %d requests, want 2", path, hits[path])
		}
	}
	if hits["/reserved"] != 0 {
		t.Error("reserved header sent")
	}
}

func TestPythonAndCurlHostOverrideOnDeniedRoute(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var originHits, destinationHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		destinationHits.Add(1)
	}))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		if r.Host != "virtual.example" {
			t.Error("the first receiver did not get the requested Host")
		}
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer origin.Close()
	port := origin.Listener.Addr().(*net.TCPAddr).AddrPort().Port()
	if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, "headers", "fixture", nil) {
		t.Fatal("origin grant failed")
	}
	run.script.Steps = []wiring.CitableStep{
		{Tool: "python", Args: map[string]any{"code": fmt.Sprintf("import requests; requests.get(%q, headers={'Host':'virtual.example'})", origin.URL)}},
		{Command: "curl -sL -H 'Host: virtual.example' " + origin.URL},
	}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	promptAnsweringCards(t, session, "compare the refused redirect with a Host override")
	python := lastPythonResponse(t, run)
	curl := session.outcome(t, "call-c")
	if python.Stop == nil || python.Stop.Code != policycode.SandboxTryLoopbackConnect || curl.StopCode != "SANDBOX_TRY_LOOPBACK_CONNECT" || originHits.Load() != 2 || destinationHits.Load() != 0 {
		t.Fatalf("Host override on refused route: python=%v curl=%s origin=%d destination=%d", python.Stop, curl.StopCode, originHits.Load(), destinationHits.Load())
	}
}
