//go:build darwin || linux

package databasejourney

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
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

func waitForReadyPIDs(t *testing.T, readyPath string, onTimeout func()) probePIDs {
	t.Helper()
	var pids probePIDs
	deadline := time.Now().Add(30 * time.Second)
	for {
		raw, err := os.ReadFile(readyPath)
		if err == nil {
			testutil.FailErr(t, "decode ready PIDs", json.Unmarshal(raw, &pids))
			return pids
		}
		if time.Now().After(deadline) {
			if onTimeout != nil {
				onTimeout()
			}
			t.Fatalf("deadlock guard: probe never became ready: %v", err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func assertReparentedDescendantGone(t *testing.T, inc osprocess.Incarnation, label string) {
	t.Helper()
	reapDeadline := time.Now().Add(5 * time.Second)
	for {
		err := osprocess.Signal(inc, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(reapDeadline) {
			t.Fatalf("%s incarnation %+v survived cleanup: %v", label, inc, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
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
     "with open(sys.argv[1] + '.tmp', 'w') as f:\n"
     "    json.dump({'script': int(sys.argv[2]), 'sidecar': os.getpid(), 'descendant': child.pid}, f)\n"
     "os.replace(sys.argv[1] + '.tmp', sys.argv[1])\n"
     "time.sleep(300)\n",
     sys.argv[2], str(os.getpid())],
    cwd=os.getcwd(),
    env=dict(os.environ),
    log_path=sys.argv[3],
)
while not os.path.exists(sys.argv[2]):
    if sidecar.poll() is not None:
        raise RuntimeError(f"sidecar exited early: {sidecar.returncode}")
    time.sleep(0.02)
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

	pids := waitForReadyPIDs(t, readyPath, cancel)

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
	assertReparentedDescendantGone(t, descendantInc, "sidecar descendant")
}

func TestLeaderExitStillCleansUpTermIgnoringDescendant(t *testing.T) {
	tmp := t.TempDir()
	readyPath := filepath.Join(tmp, "ready.json")
	logPath := filepath.Join(tmp, "sidecar.log")
	sup := newSidecarSupervisor()

	// Sidecar spawns a descendant that ignores SIGTERM, publishes its PID, and
	// exits immediately. Group tracking must survive leader exit until cleanup.
	resp := sup.handle(sidecarRequest{
		Op: "start",
		Argv: []string{
			"python3", "-c",
			"import json, os, subprocess, sys\n" +
				"child = subprocess.Popen([sys.executable, '-c', " +
				"'import signal, time; signal.signal(signal.SIGTERM, signal.SIG_IGN); time.sleep(300)'])\n" +
				"with open(sys.argv[1] + '.tmp', 'w') as f:\n" +
				"    json.dump({'sidecar': os.getpid(), 'descendant': child.pid}, f)\n" +
				"os.replace(sys.argv[1] + '.tmp', sys.argv[1])\n",
			readyPath,
		},
		Cwd:     tmp,
		LogPath: logPath,
	})
	if !resp.OK || resp.ID == 0 {
		t.Fatalf("expected sidecar start to succeed, got %+v", resp)
	}

	pids := waitForReadyPIDs(t, readyPath, nil)
	descendantInc, ok := osprocess.IncarnationOf(pids.Descendant)
	if !ok {
		t.Fatalf("descendant pid %d not alive before leader exit cleanup", pids.Descendant)
	}
	t.Cleanup(func() {
		_ = osprocess.Signal(descendantInc, syscall.SIGKILL)
		_ = sup.killAll()
	})

	// Wait until the leader has definitely exited (while still held unreaped).
	sc := sup.procs[resp.ID]
	select {
	case <-sc.leaderExited:
	case <-time.After(15 * time.Second):
		t.Fatal("deadlock guard: sidecar leader never exited")
	}

	// Descendant must still be alive before cleanup, proving this test exercises
	// post-leader-exit group cleanup rather than an already-dead child.
	if err := osprocess.Signal(descendantInc, 0); err != nil {
		t.Fatalf("descendant exited before cleanup: %v", err)
	}

	testutil.FailErr(t, "killAll after leader exit", sup.killAll())
	assertReparentedDescendantGone(t, descendantInc, "TERM-ignoring descendant after leader exit")
}

func TestFailedCustodyAfterSpawnKillsGroupAndRejects(t *testing.T) {
	tmp := t.TempDir()
	readyPath := filepath.Join(tmp, "ready.json")
	logPath := filepath.Join(tmp, "sidecar.log")
	sup := newSidecarSupervisor()

	var sidecarInc, descendantInc osprocess.Incarnation
	var captured bool
	sup.incarnationOf = func(pid int) (osprocess.Incarnation, bool) {
		pids := waitForReadyPIDs(t, readyPath, nil)
		var ok1, ok2 bool
		sidecarInc, ok1 = osprocess.IncarnationOf(pids.Sidecar)
		descendantInc, ok2 = osprocess.IncarnationOf(pids.Descendant)
		captured = ok1 && ok2
		// Inject custody capture failure AFTER cmd.Start() and descendant spawn.
		return osprocess.Incarnation{}, false
	}

	resp := sup.handle(sidecarRequest{
		Op: "start",
		Argv: []string{
			"python3", "-c",
			"import json, os, subprocess, sys, time\n" +
				"child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(300)'])\n" +
				"with open(sys.argv[1] + '.tmp', 'w') as f:\n" +
				"    json.dump({'sidecar': os.getpid(), 'descendant': child.pid}, f)\n" +
				"os.replace(sys.argv[1] + '.tmp', sys.argv[1])\n" +
				"time.sleep(300)\n",
			readyPath,
		},
		Cwd:     tmp,
		LogPath: logPath,
	})
	t.Cleanup(func() {
		if captured {
			_ = osprocess.SignalGroup(sidecarInc, syscall.SIGKILL)
			_ = osprocess.Signal(descendantInc, syscall.SIGKILL)
		}
	})

	if !captured {
		t.Fatal("failed to capture live sidecar and descendant incarnations before injected failure")
	}
	if resp.OK || resp.Code != codeIncarnationFailed {
		t.Fatalf("expected structured incarnation_failed rejection, got %+v", resp)
	}
	if len(sup.procs) != 0 {
		t.Fatalf("failed custody left %d tracked sidecars", len(sup.procs))
	}
	if err := osprocess.Signal(sidecarInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("sidecar incarnation %+v survived failed custody cleanup: %v", sidecarInc, err)
	}
	assertReparentedDescendantGone(t, descendantInc, "descendant after failed custody")
}

func TestManagedSidecarLifecycleAndCustodyRejection(t *testing.T) {
	module := configlayout.FindModuleRoot()
	smokeDir := filepath.Join(module, "test", "smoke", "testdata", "database")
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "sidecar.log")
	scriptPath := filepath.Join(tmp, "lifecycle.py")

	// Exercises positive custody (start, poll, graceful stop, crash),
	// structured negative-ACK rejection, and closed-pipe EOF rejection without
	// matching error prose.
	script := `import os, subprocess, sys, time
sys.path.insert(0, sys.argv[1])
from smoke_journey import ControlError, _control_call, start_managed_sidecar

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
assert sc2.crash() == -9 and sc2.poll() == -9, sc2.returncode

# The managed status is the one subprocess reports for the same program, for a
# clean exit, a failure and a signal, whether it is polled or stopped.
def observed(source, end):
    argv = [sys.executable, "-c", source]
    managed = start_managed_sidecar(argv, cwd=os.getcwd(), env=dict(os.environ), log_path=sys.argv[2])
    first = end(managed)
    assert managed.poll() == first and managed.returncode == first, (managed.returncode, first)
    return first, subprocess.run(argv).returncode

def polled(sidecar):
    while sidecar.poll() is None:
        time.sleep(0.02)
    return sidecar.returncode

ends = {
    "clean": "",
    "failure": "raise SystemExit(7)",
    "killed": "import os, signal; os.kill(os.getpid(), signal.SIGKILL)",
}
for name, source in ends.items():
    managed, direct = observed(source, polled)
    assert managed is not None and managed == direct, (name, managed, direct)

handler = ("import signal, sys, time; signal.signal(signal.SIGTERM, lambda *_: sys.exit(%d)); "
           "open(sys.argv[1], 'w').close(); time.sleep(300)")
for status in (0, 7):
    ready = sys.argv[2] + f".{status}"
    stopped = start_managed_sidecar([sys.executable, "-c", handler % status, ready],
                                    cwd=os.getcwd(), env=dict(os.environ), log_path=sys.argv[2])
    while not os.path.exists(ready):
        assert stopped.poll() is None
        time.sleep(0.02)
    assert stopped.stop(timeout=20) == status and stopped.poll() == status, (status, stopped.returncode)

try:
    start_managed_sidecar(
        ["/nonexistent/paintedwolf-missing-sidecar-binary"],
        cwd=os.getcwd(),
        env=dict(os.environ),
        log_path=sys.argv[2],
    )
except ControlError as exc:
    assert exc.code == "start_failed", exc.code
else:
    raise AssertionError("expected ControlError on failed sidecar start")

# EOF on the control response pipe must never be treated as success.
r_req, w_req = os.pipe()
r_resp, w_resp = os.pipe()
os.close(w_resp)
try:
    with os.fdopen(r_resp, "rb", buffering=0) as rf:
        try:
            _control_call(w_req, rf, {"op": "status", "id": 1})
        except ControlError as exc:
            assert exc.code == "eof", exc.code
        else:
            raise AssertionError("expected ControlError on control EOF")
finally:
    os.close(r_req)
    os.close(w_req)
`
	testutil.FailErr(t, "write lifecycle script", os.WriteFile(scriptPath, []byte(script), 0o600))
	out, err := runScript(t.Context(), filepath.Dir(module), scriptPath, smokeDir, logPath)
	if err != nil {
		t.Fatalf("lifecycle script failed: %v\n%s", err, out)
	}

	// Verify supervisor rejects start after cancellation without spawning any process.
	markerPath := filepath.Join(tmp, "must-not-exist")
	sup := newSidecarSupervisor()
	testutil.FailErr(t, "killAll on empty supervisor", sup.killAll())
	resp := sup.handle(sidecarRequest{
		Op:      "start",
		Argv:    []string{"python3", "-c", "open('" + markerPath + "', 'w').close()"},
		Cwd:     tmp,
		LogPath: logPath,
	})
	if resp.OK || resp.Code != codeRunnerCanceled {
		t.Fatalf("expected structured runner_canceled rejection, got %+v", resp)
	}
	if _, statErr := os.Stat(markerPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled supervisor spawned process (marker stat=%v)", statErr)
	}
	if bad := sup.handle(sidecarRequest{Op: "bogus"}); bad.OK || bad.Code != codeUnknownOp {
		t.Fatalf("expected structured unknown_op rejection, got %+v", bad)
	}
}

func TestObservationErrorNotTreatedAsExit(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "sidecar.log")
	sup := newSidecarSupervisor()
	sup.awaitExit = func(int) error {
		return errors.New("injected kqueue failure")
	}

	resp := sup.handle(sidecarRequest{
		Op:      "start",
		Argv:    []string{"python3", "-c", "import time; time.sleep(300)"},
		Cwd:     tmp,
		LogPath: logPath,
	})
	if !resp.OK || resp.ID == 0 {
		t.Fatalf("expected sidecar start to succeed, got %+v", resp)
	}
	sidecarInc, ok := osprocess.IncarnationOf(resp.PID)
	if !ok {
		t.Fatalf("sidecar pid %d not alive after start", resp.PID)
	}
	t.Cleanup(func() {
		_ = sup.killAll()
		_ = osprocess.SignalGroup(sidecarInc, syscall.SIGKILL)
	})

	sc := sup.procs[resp.ID]
	select {
	case <-sc.observeFailed:
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock guard: observeFailed never closed")
	}

	// Observation failure must report observe_failed rather than Exited: true,
	// and must not kill or reap the still-running sidecar.
	st := sup.handle(sidecarRequest{Op: "status", ID: resp.ID})
	if st.OK || st.Exited || st.Code != codeObserveFailed {
		t.Fatalf("expected structured observe_failed without Exited, got %+v", st)
	}
	if err := osprocess.Signal(sidecarInc, 0); err != nil {
		t.Fatalf("sidecar died on observation error: %v", err)
	}

	testutil.FailErr(t, "killAll after observation error", sup.killAll())
	if err := osprocess.Signal(sidecarInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("sidecar survived killAll: %v", err)
	}
}

func TestKillGroupAndReapSurfacesSignalFailureWithoutBlocking(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "sidecar.log")
	sup := newSidecarSupervisor()

	resp := sup.handle(sidecarRequest{
		Op:      "start",
		Argv:    []string{"python3", "-c", "import time; time.sleep(300)"},
		Cwd:     tmp,
		LogPath: logPath,
	})
	if !resp.OK || resp.ID == 0 {
		t.Fatalf("expected sidecar start to succeed, got %+v", resp)
	}
	sidecarInc, ok := osprocess.IncarnationOf(resp.PID)
	if !ok {
		t.Fatalf("sidecar pid %d not alive after start", resp.PID)
	}
	t.Cleanup(func() {
		sup.mu.Lock()
		sup.signalGroup = signalOwnedGroupIgnoreDone
		sup.mu.Unlock()
		_ = sup.killAll()
		_ = osprocess.SignalGroup(sidecarInc, syscall.SIGKILL)
	})

	// Inject a signal failure; killAll must return the error immediately without
	// blocking on cmd.Wait() for the still-running sidecar.
	sup.mu.Lock()
	sup.signalGroup = func(*os.Process, syscall.Signal) error {
		return syscall.EPERM
	}
	sup.mu.Unlock()

	errCh := make(chan error, 1)
	go func() {
		errCh <- sup.killAll()
	}()
	select {
	case err := <-errCh:
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("expected EPERM from killAll, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("deadlock guard: killAll blocked on cmd.Wait() after signal failure")
	}

	// Restore real signaling and confirm cleanup completes cleanly.
	sup.mu.Lock()
	sup.signalGroup = signalOwnedGroupIgnoreDone
	sup.mu.Unlock()
	testutil.FailErr(t, "killAll after restoring signalGroup", sup.killAll())
	if err := osprocess.Signal(sidecarInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("sidecar survived restored killAll: %v", err)
	}
}

func TestReapTimeoutSharesSingleWaitAndForbidsResignaling(t *testing.T) {
	tmp := t.TempDir()
	logPath := filepath.Join(tmp, "sidecar.log")
	sup := newSidecarSupervisor()
	sup.waitTimeout = 50 * time.Millisecond

	var signalCalls, waitCalls atomic.Int32
	waitEntered := make(chan struct{})
	releaseWait := make(chan struct{})

	sup.signalGroup = func(proc *os.Process, sig syscall.Signal) error {
		signalCalls.Add(1)
		return signalOwnedGroupIgnoreDone(proc, sig)
	}
	sup.waitProcess = func(cmd *exec.Cmd) (int, error) {
		if waitCalls.Add(1) == 1 {
			close(waitEntered)
		}
		<-releaseWait
		return waitCmdProcess(cmd)
	}

	resp := sup.handle(sidecarRequest{
		Op:      "start",
		Argv:    []string{"python3", "-c", "import time; time.sleep(300)"},
		Cwd:     tmp,
		LogPath: logPath,
	})
	if !resp.OK || resp.ID == 0 {
		t.Fatalf("expected sidecar start to succeed, got %+v", resp)
	}
	sidecarInc, ok := osprocess.IncarnationOf(resp.PID)
	if !ok {
		t.Fatalf("sidecar pid %d not alive after start", resp.PID)
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			close(releaseWait)
		}
	}
	t.Cleanup(func() {
		releaseOnce()
		sup.mu.Lock()
		sup.waitTimeout = defaultReapTimeout
		sup.mu.Unlock()
		_ = sup.killAll()
		_ = osprocess.SignalGroup(sidecarInc, syscall.SIGKILL)
	})

	// First killAll sends SIGKILL once, publishes reapStarted, and times out
	// while the single wait goroutine is still blocked on releaseWait.
	if err := sup.killAll(); err == nil {
		t.Fatal("expected reap timeout error on first killAll, got nil")
	}
	<-waitEntered
	if got := signalCalls.Load(); got != 1 {
		t.Fatalf("signalCalls after first killAll = %d, want 1", got)
	}
	if got := waitCalls.Load(); got != 1 {
		t.Fatalf("waitCalls after first killAll = %d, want 1", got)
	}

	// While reaping is in flight, status, stop, and repeated killAll must never
	// signal the PID/PGID again or start a second Wait.
	if st := sup.handle(sidecarRequest{Op: "status", ID: resp.ID}); st.OK || st.Code != codeCleanupFailed {
		t.Fatalf("expected cleanup_failed while reap in progress, got %+v", st)
	}
	if stp := sup.handle(sidecarRequest{Op: "stop", ID: resp.ID, Signal: "TERM", TimeoutMS: 50}); stp.OK || stp.Code != codeCleanupFailed {
		t.Fatalf("expected cleanup_failed from stop while reap in progress, got %+v", stp)
	}
	if err := sup.killAll(); err == nil {
		t.Fatal("expected timeout on repeated killAll while reap in progress, got nil")
	}
	if got := signalCalls.Load(); got != 1 {
		t.Fatalf("signalCalls after repeated cleanup while reaping = %d, want 1", got)
	}
	if got := waitCalls.Load(); got != 1 {
		t.Fatalf("waitCalls after repeated cleanup while reaping = %d, want 1", got)
	}

	// Allow the single wait goroutine to complete late; repeated cleanup and
	// status/stop must share its completion result without resignaling.
	sup.mu.Lock()
	sup.waitTimeout = defaultReapTimeout
	sup.mu.Unlock()
	releaseOnce()

	testutil.FailErr(t, "killAll after late reap completion", sup.killAll())
	if st := sup.handle(sidecarRequest{Op: "status", ID: resp.ID}); !st.OK || !st.Exited {
		t.Fatalf("expected status Exited after late reap completion, got %+v", st)
	}
	if stp := sup.handle(sidecarRequest{Op: "stop", ID: resp.ID, Signal: "KILL"}); !stp.OK || !stp.Exited {
		t.Fatalf("expected stop Exited after late reap completion, got %+v", stp)
	}
	if got := signalCalls.Load(); got != 1 {
		t.Fatalf("signalCalls after late completion = %d, want 1", got)
	}
	if got := waitCalls.Load(); got != 1 {
		t.Fatalf("waitCalls after late completion = %d, want 1", got)
	}
	if err := osprocess.Signal(sidecarInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("sidecar survived late reap completion: %v", err)
	}
}

func TestFailedStartupSignalingRetainsCustodyUntilLaterCleanup(t *testing.T) {
	tmp := t.TempDir()
	readyPath := filepath.Join(tmp, "ready.json")
	logPath := filepath.Join(tmp, "sidecar.log")
	sup := newSidecarSupervisor()

	var sidecarInc, descendantInc osprocess.Incarnation
	var captured bool
	sup.incarnationOf = func(pid int) (osprocess.Incarnation, bool) {
		pids := waitForReadyPIDs(t, readyPath, nil)
		var ok1, ok2 bool
		sidecarInc, ok1 = osprocess.IncarnationOf(pids.Sidecar)
		descendantInc, ok2 = osprocess.IncarnationOf(pids.Descendant)
		captured = ok1 && ok2
		return osprocess.Incarnation{}, false
	}

	var firstSignalFailed atomic.Bool
	sup.signalGroup = func(proc *os.Process, sig syscall.Signal) error {
		if firstSignalFailed.CompareAndSwap(false, true) {
			return syscall.EPERM
		}
		return signalOwnedGroupIgnoreDone(proc, sig)
	}

	resp := sup.handle(sidecarRequest{
		Op: "start",
		Argv: []string{
			"python3", "-c",
			"import json, os, subprocess, sys, time\n" +
				"child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(300)'])\n" +
				"with open(sys.argv[1] + '.tmp', 'w') as f:\n" +
				"    json.dump({'sidecar': os.getpid(), 'descendant': child.pid}, f)\n" +
				"os.replace(sys.argv[1] + '.tmp', sys.argv[1])\n" +
				"time.sleep(300)\n",
			readyPath,
		},
		Cwd:     tmp,
		LogPath: logPath,
	})
	t.Cleanup(func() {
		sup.mu.Lock()
		sup.signalGroup = signalOwnedGroupIgnoreDone
		sup.mu.Unlock()
		_ = sup.killAll()
		if captured {
			_ = osprocess.SignalGroup(sidecarInc, syscall.SIGKILL)
			_ = osprocess.Signal(descendantInc, syscall.SIGKILL)
		}
	})

	if !captured {
		t.Fatal("failed to capture live sidecar and descendant incarnations")
	}
	if resp.OK || resp.Code != codeIncarnationFailed {
		t.Fatalf("expected incarnation_failed rejection, got %+v", resp)
	}
	// Both sidecar and descendant survived the injected EPERM, so the
	// supervisor must retain cleanup custody in sup.procs.
	if err := osprocess.Signal(sidecarInc, 0); err != nil {
		t.Fatalf("sidecar died despite injected EPERM: %v", err)
	}
	if err := osprocess.Signal(descendantInc, 0); err != nil {
		t.Fatalf("descendant died despite injected EPERM: %v", err)
	}

	// A subsequent killAll() (now with working signalGroup) must clean up both
	// the retained sidecar and its live descendant.
	testutil.FailErr(t, "killAll after failed startup signaling", sup.killAll())
	if err := osprocess.Signal(sidecarInc, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("retained sidecar survived killAll: %v", err)
	}
	assertReparentedDescendantGone(t, descendantInc, "retained descendant after failed startup signaling")
}

// A journey waits on the stream Den reads. A stream that ends early must fail
// the wait with its reason, and events sent before the end must still count.
func TestDenFeedWaitEndsWithTheStream(t *testing.T) {
	smokeDir := filepath.Join(configlayout.FindModuleRoot(), "test", "smoke", "testdata", "database")
	scriptPath := filepath.Join(t.TempDir(), "probe.py")
	probe := `import json, sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from threading import Thread
from types import SimpleNamespace
sys.path.insert(0, sys.argv[1])
from journey_cases import DenFeed, await_state

PROJECT = {"id": "p1", "is_draft": True, "roots": [], "promotion": {"phase": "queued"}}

class Host(BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200)
        self.end_headers()
        line = json.dumps({"topic": "project", "data": {"project": PROJECT}})
        self.wfile.write(f"data: {line}\n\n".encode())
        if "p2" in self.path:
            self.wfile.write(b"data: {broken\n\n")

    def log_message(self, *_):
        pass

host = HTTPServer(("127.0.0.1", 0), Host)
Thread(target=host.serve_forever, daemon=True).start()
client = SimpleNamespace(base_url=f"http://127.0.0.1:{host.server_port}", token="t")

feed = DenFeed(client, "p1")
feed.thread.join()
states = await_state(feed.projects, lambda seen: seen, "first state", feed.ended)
assert states == [(True, "queued", None, ())], states
for project, reason in (("p1", "closed the stream"), ("p2", "JSONDecodeError")):
    feed = DenFeed(client, project)
    try:
        await_state(feed.projects, lambda seen: len(seen) > 1, "second state", feed.ended)
    except AssertionError as error:
        assert "second state" in str(error) and reason in str(error), error
    else:
        raise SystemExit("the wait succeeded without its state")
`
	testutil.FailErr(t, "write probe script", os.WriteFile(scriptPath, []byte(probe), 0o600))
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "python3", "-B", scriptPath, smokeDir).CombinedOutput()
	if err != nil {
		t.Fatalf("den feed probe: %v (deadlock guard: %v)\n%s", err, ctx.Err(), out)
	}
}
