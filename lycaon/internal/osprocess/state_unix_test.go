//go:build linux || darwin

package osprocess_test

import (
	"os/exec"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStateOfObservesRunningStoppedAndExited(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	testutil.FailErr(t, "start sleep", cmd.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	inc, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("incarnation unavailable")
	}
	if got := osprocess.StateOf(inc); got != osprocess.StateRunning {
		t.Fatalf("initial state = %v, want StateRunning", got)
	}
	testutil.FailErr(t, "SIGSTOP", osprocess.Signal(inc, syscall.SIGSTOP))
	testutil.WaitFor(t, "process reaches StateStopped", func() bool {
		return osprocess.StateOf(inc) == osprocess.StateStopped
	})
	testutil.FailErr(t, "SIGKILL", osprocess.Signal(inc, syscall.SIGKILL))
	err := cmd.Wait()
	waited = true
	if err == nil {
		t.Fatal("killed sleep exited 0")
	}
	if got := osprocess.StateOf(inc); got != osprocess.StateExited {
		t.Fatalf("post-exit state = %v, want StateExited", got)
	}
	if got := osprocess.StateOf(osprocess.Incarnation{PID: inc.PID, Start: inc.Start - 1}); got != osprocess.StateExited {
		t.Fatalf("mismatched incarnation state = %v, want StateExited", got)
	}
	if got := osprocess.StateOf(osprocess.Incarnation{}); got != osprocess.StateExited {
		t.Fatalf("zero incarnation state = %v, want StateExited", got)
	}
}
