//go:build darwin || linux

package osprocess

import (
	"os/exec"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPhaseFollowsAProcessToItsEnd(t *testing.T) {
	cmd := exec.Command("cat")
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "open stdin", err)
	testutil.FailErr(t, "start cat", cmd.Start())
	t.Cleanup(func() { _, _ = stdin.Close(), cmd.Process.Kill() })
	inc, ok := IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("incarnation unavailable")
	}
	if got := inc.Phase(); got != PhaseRunning {
		t.Fatalf("started process phase = %v, want running", got)
	}
	reach := func(sig syscall.Signal, want Phase) {
		testutil.FailErr(t, "signal the process", Signal(inc, sig))
		testutil.WaitFor(t, "the signal takes effect", func() bool { return inc.Phase() == want })
	}
	reach(syscall.SIGSTOP, PhaseStopped)
	reach(syscall.SIGCONT, PhaseRunning)
	reach(syscall.SIGKILL, PhaseExited)
	if got := (Incarnation{PID: inc.PID, Start: inc.Start + 1}).Phase(); got != PhaseGone {
		t.Fatalf("another incarnation's phase = %v, want gone", got)
	}
	_ = cmd.Wait()
	if got := inc.Phase(); got != PhaseGone {
		t.Fatalf("reaped process phase = %v, want gone", got)
	}
}
