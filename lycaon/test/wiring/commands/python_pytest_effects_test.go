package commands

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/test/wiring"
)

// A test run reports the files it left behind, in the project or in scratch,
// and nothing when it only read or its changes were discarded.
func TestPytestReportsWhatItChanged(t *testing.T) {
	run, _ := newSecretSinkRun(t)
	requirePythonHTTPRuntime(t, run)
	run.seed(t, "data.txt", "v1")
	session := &commandProgramSession{h: run.h, session: run.session, dir: run.dir}
	for i, tc := range []struct {
		name, body      string
		status, effects int
		saved           bool
	}{
		{name: "reads", body: "    assert open('data.txt').read() == 'v1'\n"},
		{name: "writes", body: "    open('writes.txt', 'w').write('x')\n", effects: 1, saved: true},
		{name: "discarded", body: "    open('discarded.txt', 'w').write('x')\n    assert False\n", status: 1},
		{name: "scratch", body: "    open(tempfile.gettempdir() + '/left.txt', 'w').write('x')\n    assert False\n", status: 1, effects: 1},
	} {
		run.seed(t, "test_"+tc.name+".py", "import tempfile\ndef test_it():\n"+tc.body)
		run.script.Steps = append(run.script.Steps, wiring.CitableStep{Command: "pytest -q test_" + tc.name + ".py"})
		promptAnsweringCards(t, session, "run the "+tc.name+" test")
		got := session.outcome(t, "call-"+string(rune('b'+i)))
		if got.Status != tc.status || got.CompletedEffects != tc.effects || got.UncertainEffects != 0 {
			t.Errorf("%s: status %d completed %d uncertain %d, want status %d completed %d\n%s%s", tc.name, got.Status, got.CompletedEffects, got.UncertainEffects, tc.status, tc.effects, got.Stdout, got.Stderr)
		}
		if _, err := os.Stat(filepath.Join(run.dir, tc.name+".txt")); (err == nil) != tc.saved {
			t.Errorf("%s: file saved = %t, want %t", tc.name, err == nil, tc.saved)
		}
	}
}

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
		if !grantLoopbackConnect(run.h, run.session, []uint16{port}, fmt.Sprintf("pytest-redirect-%d", port)) {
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
