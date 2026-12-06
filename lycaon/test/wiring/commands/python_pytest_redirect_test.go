package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

func TestPythonPytestSeparatelyGrantedRedirectPort(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	var arrivals atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { arrivals.Add(1); io.WriteString(w, "arrived") }))
	defer target.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, http.StatusFound) }))
	defer origin.Close()
	for _, srv := range []*httptest.Server{origin, target} {
		port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port)
		if !run.h.Server.Admin.Capabilities.Installation.Loopback.GrantChat(run.session, []uint16{port}, fmt.Sprintf("pytest-redirect-%d", port), "fixture", nil) {
			t.Fatal("could not grant fixture port")
		}
	}
	run.seed(t, "test_redirect.py", fmt.Sprintf("import requests\ndef test_redirect():\n    requests.get(%q)\n", origin.URL))
	run.seed(t, "test_direct.py", fmt.Sprintf("import requests\ndef test_direct():\n    assert requests.get(%q).text == 'arrived'\n", target.URL))
	run.script.Steps = []wiring.CitableStep{{Command: "pytest -s -q test_redirect.py"}}
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	promptAnsweringCards(t, session, "check the redirect")
	first := session.outcome(t, "call-b")
	if first.StopCode != "SANDBOX_TRY_LOOPBACK_CONNECT" || arrivals.Load() != 0 {
		t.Fatalf("redirect stop=%s target requests=%d", first.StopCode, arrivals.Load())
	}
	run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "pytest -s -q test_direct.py"})
	promptAnsweringCards(t, session, "check the target directly")
	direct := session.outcome(t, "call-c")
	if direct.Status != 0 || direct.StopCode != "" || arrivals.Load() != 1 {
		t.Fatalf("direct status=%d stop=%s target requests=%d", direct.Status, direct.StopCode, arrivals.Load())
	}
}
