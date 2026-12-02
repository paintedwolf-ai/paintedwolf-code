package commands

import (
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/pythonhttp/pyhttpfixture"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonAndCurlNativeHeaderReview(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	svc := run.h.Commands.PortablePython()
	if svc == nil {
		t.Skip("staged portable Python is unavailable")
	}
	var mu sync.Mutex
	hits := map[string]int{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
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
		py("requests.get(url+'/reserved',headers={'Host':'other.example'})"), curl("-H 'Host: other.example'", "/reserved"),
	}
	promptAnsweringCards(t, &commandProgramSession{h: run.h, session: run.session, dir: run.dir}, "compare header and status handling")
	result := lastPythonResponse(t, run)
	outcomes := run.outcomes(t)
	if result.Stop == nil || result.Stop.Code != "HTTP_REQUEST_HEADER_CONTROLLED" || result.Stop.ControlledHeader != "Host" || len(outcomes) != 5 || outcomes[4].stopCode != "HTTP_REQUEST_HEADER_CONTROLLED" {
		t.Fatalf("reserved header: python=%v curl=%v", result.Stop, outcomes)
	}
	for _, outcome := range outcomes[:4] {
		if outcome.stopCode != "" {
			t.Fatalf("curl stopped: %v", outcome)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for _, path := range []string{"/basic", "/cookie", "/status", "/plain"} {
		if hits[path] != 2 {
			t.Errorf("%s received %d requests, want 2", path, hits[path])
		}
	}
	if hits["/reserved"] != 0 {
		t.Error("reserved header sent")
	}
}
