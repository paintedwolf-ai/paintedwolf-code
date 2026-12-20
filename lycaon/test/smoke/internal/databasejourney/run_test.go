//go:build darwin || linux

package databasejourney

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

type probePIDs struct {
	Script     int `json:"script"`
	Sidecar    int `json:"sidecar"`
	Descendant int `json:"descendant"`
}

func TestOuterCancellationCleansUpDetachedSidecarAndDescendants(t *testing.T) {
	module := configlayout.FindModuleRoot()
	smokeDir := filepath.Join(module, "test", "smoke", "testdata", "database")
	tmp := t.TempDir()
	readyPath := filepath.Join(tmp, "ready.json")
	logPath := filepath.Join(tmp, "sidecar.log")
	scriptPath := filepath.Join(tmp, "probe.py")
	probe := `import json, os, signal, sys, time
sys.path.insert(0, sys.argv[1])
from smoke_journey import start_managed_sidecar

signal.signal(signal.SIGTERM, signal.SIG_IGN)
sidecar = start_managed_sidecar(
    [sys.executable, "-c",
     "import json, os, subprocess, sys, time\n"
     "child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(300)'])\n"
     "with open(sys.argv[1], 'w') as f:\n"
     "    json.dump({'script': int(sys.argv[2]), 'sidecar': os.getpid(), 'descendant': child.pid}, f)\n"
     "time.sleep(300)\n",
     sys.argv[2] + ".tmp", str(os.getpid())],
    cwd=os.getcwd(),
    env=dict(os.environ),
    log_path=sys.argv[3],
)
while not os.path.exists(sys.argv[2] + ".tmp"):
    if sidecar.poll() is not None:
        raise RuntimeError(f"sidecar exited early: {sidecar.returncode}")
    time.sleep(0.02)
os.replace(sys.argv[2] + ".tmp", sys.argv[2])
try:
    time.sleep(300)
finally:
    pass
`
	testutil.FailErr(t, "write probe script", os.WriteFile(scriptPath, []byte(probe), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := runScript(ctx, filepath.Dir(module), scriptPath, smokeDir, readyPath, logPath)
		done <- err
	}()

	var pids probePIDs
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, err := os.ReadFile(readyPath)
		if err == nil {
			testutil.FailErr(t, "decode ready PIDs", json.Unmarshal(raw, &pids))
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("deadlock guard: probe never became ready: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}

	scriptInc, ok := osprocess.IncarnationOf(pids.Script)
	if !ok {
		t.Fatalf("script pid %d not alive before cancel", pids.Script)
	}
	sidecarInc, ok := osprocess.IncarnationOf(pids.Sidecar)
	if !ok {
		t.Fatalf("sidecar pid %d not alive before cancel", pids.Sidecar)
	}
	descendantInc, ok := osprocess.IncarnationOf(pids.Descendant)
	if !ok {
		t.Fatalf("descendant pid %d not alive before cancel", pids.Descendant)
	}
	t.Cleanup(func() {
		_ = osprocess.SignalGroup(sidecarInc, syscall.SIGKILL)
		_ = osprocess.Signal(descendantInc, syscall.SIGKILL)
		_ = osprocess.SignalGroup(scriptInc, syscall.SIGKILL)
	})

	// Cancel the outer context while the script is blocked and ignoring SIGTERM.
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected cancellation error from runScript, got nil")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("deadlock guard: runScript did not return after outer cancellation")
	}

	// Decisive process-lifetime observation: by the time runScript returns,
	// Go has killed and reaped both the script and every Go-owned sidecar group.
	if err := osprocess.Signal(scriptInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("script incarnation %+v survived outer cancellation: %v", scriptInc, err)
	}
	if err := osprocess.Signal(sidecarInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("detached sidecar incarnation %+v survived outer cancellation: %v", sidecarInc, err)
	}
	// The grandchild was reparented to init when the sidecar died; allow init
	// to reap the zombie while still asserting ESRCH as the decisive outcome.
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		err := osprocess.Signal(descendantInc, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("sidecar descendant incarnation %+v survived outer cancellation: %v", descendantInc, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestManagedSidecarLifecycleAndOwnershipRejection(t *testing.T) {
	module := configlayout.FindModuleRoot()
	smokeDir := filepath.Join(module, "test", "smoke", "testdata", "database")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "sidecar.log")
	scriptPath := filepath.Join(tmp, "lifecycle.py")

	// Exercises positive ownership (start, poll, graceful stop, crash),
	// negative-ACK rejection, and closed-pipe EOF rejection.
	script := `import os, sys
sys.path.insert(0, sys.argv[1])
from smoke_journey import _control_call, start_managed_sidecar

sc = start_managed_sidecar(
    [sys.executable, "-c", "import time; time.sleep(300)"],
    cwd=os.getcwd(),
    env=dict(os.environ),
    log_path=sys.argv[2],
)
assert sc.poll() is None
sc.stop(timeout=5)
assert sc.poll() is not None

sc2 = start_managed_sidecar(
    [sys.executable, "-c", "import time; time.sleep(300)"],
    cwd=os.getcwd(),
    env=dict(os.environ),
    log_path=sys.argv[2],
)
sc2.crash()
assert sc2.poll() is not None

try:
    start_managed_sidecar(
        ["/nonexistent/paintedwolf-missing-sidecar-binary"],
        cwd=os.getcwd(),
        env=dict(os.environ),
        log_path=sys.argv[2],
    )
except RuntimeError as exc:
    assert "rejected" in str(exc), str(exc)
else:
    raise AssertionError("expected RuntimeError on failed sidecar start")

# EOF on the control response pipe must never be treated as success.
r_req, w_req = os.pipe()
r_resp, w_resp = os.pipe()
os.close(w_resp)
try:
    with os.fdopen(r_resp, "rb", buffering=0) as rf:
        try:
            _control_call(w_req, rf, {"op": "status", "id": 1})
        except RuntimeError as exc:
            assert "EOF" in str(exc), str(exc)
        else:
            raise AssertionError("expected RuntimeError on control EOF")
finally:
    os.close(r_req)
    os.close(w_req)
`
	testutil.FailErr(t, "write lifecycle script", os.WriteFile(scriptPath, []byte(script), 0o600))
	out, err := runScript(t.Context(), filepath.Dir(module), scriptPath, smokeDir, logPath)
	if err != nil {
		t.Fatalf("lifecycle script failed: %v\n%s", err, out)
	}

	// Verify supervisor rejects start after cancellation without spawning.
	sup := newSidecarSupervisor()
	testutil.FailErr(t, "killAll on empty supervisor", sup.killAll())
	resp := sup.handle(sidecarRequest{Op: "start", Argv: []string{"/bin/true"}, LogPath: logPath})
	if resp.OK || !strings.Contains(resp.Error, "canceled") {
		t.Fatalf("expected canceled rejection, got %+v", resp)
	}
	if bad := sup.handle(sidecarRequest{Op: "bogus"}); bad.OK || bad.Error == "" {
		t.Fatalf("expected unknown-op rejection, got %+v", bad)
	}
}
