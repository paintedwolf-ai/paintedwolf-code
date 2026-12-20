//go:build darwin || linux

package databasejourney

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

func incarnationGone(inc osprocess.Incarnation, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		err := osprocess.Signal(inc, 0)
		if errors.Is(err, syscall.ESRCH) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestOuterCancellationCleansUpDetachedSidecarAndDescendants(t *testing.T) {
	module := configlayout.FindModuleRoot()
	smokeDir := filepath.Join(module, "test", "smoke", "testdata", "database")
	tmp := t.TempDir()
	readyPath := filepath.Join(tmp, "ready.json")
	scriptPath := filepath.Join(tmp, "probe.py")
	probe := `import json, os, signal, subprocess, sys, time
sys.path.insert(0, sys.argv[1])
from smoke_journey import register_sidecar

signal.signal(signal.SIGTERM, signal.SIG_IGN)
sidecar = subprocess.Popen(
    [sys.executable, "-c",
     "import json, os, subprocess, sys, time\n"
     "child = subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(300)'])\n"
     "with open(sys.argv[1], 'w') as f:\n"
     "    json.dump({'script': int(sys.argv[2]), 'sidecar': os.getpid(), 'descendant': child.pid}, f)\n"
     "time.sleep(300)\n",
     sys.argv[2] + ".tmp", str(os.getpid())],
    start_new_session=True,
)
register_sidecar(sidecar.pid)
while not os.path.exists(sys.argv[2] + ".tmp"):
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
		_, err := runScript(ctx, filepath.Dir(module), scriptPath, smokeDir, readyPath)
		done <- err
	}()

	var pids probePIDs
	deadline := time.Now().Add(15 * time.Second)
	for {
		raw, err := os.ReadFile(readyPath)
		if err == nil {
			testutil.FailErr(t, "decode ready PIDs", json.Unmarshal(raw, &pids))
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("probe never became ready: %v", err)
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
	case <-time.After(15 * time.Second):
		t.Fatal("runScript did not return promptly after outer cancellation")
	}

	if !incarnationGone(scriptInc, 5*time.Second) {
		t.Fatalf("script incarnation %+v survived outer cancellation", scriptInc)
	}
	if !incarnationGone(sidecarInc, 5*time.Second) {
		t.Fatalf("detached sidecar incarnation %+v survived outer cancellation", sidecarInc)
	}
	if !incarnationGone(descendantInc, 5*time.Second) {
		t.Fatalf("sidecar descendant incarnation %+v survived outer cancellation", descendantInc)
	}
}
