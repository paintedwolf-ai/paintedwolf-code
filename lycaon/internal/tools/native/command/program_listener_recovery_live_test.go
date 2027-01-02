//go:build darwin || linux

package command_test

import (
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/programtest"
	confinefixture "github.com/lycaon/lycaon/internal/testsetup/confine"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Invariant I10, live: a listener the sandbox withholds is reported with the
// listen recovery for its port, and nothing the program probed on the way
// routes to host execution. Where the platform's reports can be dropped, an
// unreported bind is allowed; a misrouted one never is.
func TestWithheldListenerRoutesToLocalListen(t *testing.T) {
	if testing.Short() {
		t.Skip("applied confinement is slow to set up")
	}
	testutil.RequireConfinement(t, confine.Available())
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to open a TCP listener")
	}
	confinefixture.RequireRefusalReports(t)
	f := newProgramFixture(t)
	var effects tools.ToolInvocationOut
	f.Configure = func(tc *tools.ToolContext) {
		effects = tools.ToolInvocationOut{}
		tc.Effects.Out = &effects
	}
	port := 18700
	for _, source := range withheldListenerSources(python) {
		port++
		out, err := f.call(t, t.Context(), "external -- "+source(port))
		testutil.FailErr(t, "run withheld listener", err)
		if outcome := decodeOutcome(t, out); outcome.Status == 0 {
			t.Fatalf("%s exited 0 without its listener", source(port))
		}
		reported := false
		for _, refusal := range effects.Facts.Confine.Refusals.Refusals {
			if refusal.Recovery == confine.RecoverHostExecution {
				t.Errorf("%s: %s routes to host execution", source(port), refusal.Display())
			}
			if refusal.Operation != "network-bind" {
				continue
			}
			reported = true
			if refusal.Recovery != confine.RecoverLocalListen || refusal.Port() != strconv.Itoa(port) {
				t.Errorf("%s: listener %s routes to %s port %q, want local_listen port %d", source(port), refusal.Display(), refusal.Recovery, refusal.Port(), port)
			}
		}
		if listenerReportsAreLossless && !reported {
			t.Errorf("%s: withheld listener unreported: %+v", source(port), effects.Facts.Confine.Refusals)
		}
	}
}

// A confined server is handed over when it listens: the inline wait never ends
// here, and the server runs until the test connects.
func TestAConfinedServerIsHandedOverWhenItListens(t *testing.T) {
	testutil.RequireConfinement(t, confine.Available())
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 is required to open a TCP listener")
	}
	confinefixture.RequireRefusalReports(t)
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	testutil.FailErr(t, "find a free port", err)
	address := free.Addr().(*net.TCPAddr)
	testutil.FailErr(t, "free the port", free.Close())
	port := uint16(address.Port)
	f := newProgramFixture(t)
	f.Runtime.Clock = programtest.NewManualClock()
	f.Configure = func(tc *tools.ToolContext) {
		tc.Local.LocalListenGranted, tc.Local.LocalListenPorts = true, []uint16{port}
	}
	source := fmt.Sprintf(`import socket; s=socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("127.0.0.1", %d)); s.listen(); print("serving", flush=True); s.accept()`, port)
	out, err := f.call(t, t.Context(), "external -- "+python+" -c '"+source+"'")
	testutil.FailErr(t, "start the server", err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running server", json.Unmarshal([]byte(out), &running))
	if running.State != "running" || !slices.Equal(running.ListeningPorts, []uint16{port}) {
		t.Fatalf("result = %s, want a server on port %d", out, port)
	}
	client, err := net.DialTCP("tcp4", nil, address)
	testutil.FailErr(t, "connect to the server", err)
	defer client.Close()
	status, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join the server", err)
	if stdout, stderr := continuationStreams(t, f.Fixture, running.Handle); status != 0 || stdout != "serving\n" {
		t.Fatalf("server ended with %d, stdout %q, stderr %q", status, stdout, stderr)
	}
}
