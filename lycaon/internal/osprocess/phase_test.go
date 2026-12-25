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
		testutil.FailErr(t, "signal the process", cmd.Process.Signal(sig))
		testutil.WaitFor(t, "the signal takes effect", func() bool { return inc.Phase() == want })
	}
	reach(syscall.SIGSTOP, PhaseStopped)
	reach(syscall.SIGCONT, PhaseRunning)
	reach(syscall.SIGKILL, PhaseExited)
	if got := (Incarnation{PID: inc.PID, Start: inc.Start + 1}).Phase(); got != PhaseGone {
		t.Fatalf("another incarnation's phase = %v, want gone", got)
	}
	if got := (Incarnation{PID: inc.PID}).Phase(); got != PhaseUnknown {
		t.Fatalf("phase of a PID in use without a recorded start = %v, want unknown", got)
	}
	_ = cmd.Wait()
	if got := (Incarnation{PID: inc.PID}).Phase(); got != PhaseGone {
		t.Fatalf("phase of a free PID = %v, want gone", got)
	}
	if got := inc.Phase(); got != PhaseGone {
		t.Fatalf("reaped process phase = %v, want gone", got)
	}
}

func TestSessionMembersNameTheSessionTheyAreIn(t *testing.T) {
	cmd := exec.Command("cat")
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "open stdin", err)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start session", cmd.Start())
	t.Cleanup(func() { _, _, _ = stdin.Close(), cmd.Process.Kill(), cmd.Wait() })
	leader, ok := IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("incarnation unavailable")
	}
	members, err := SessionMembers(leader.PID)
	testutil.FailErr(t, "list the session", err)
	if members, err := SessionMembers(0); err == nil {
		t.Fatalf("a listing without a session answered %v", members)
	}
	if len(members) != 1 || members[0] != leader {
		t.Fatalf("session members = %v, want only %v", members, leader)
	}
	if !leader.InSession(leader.PID) || (Incarnation{PID: leader.PID, Start: leader.Start + 1}).InSession(leader.PID) || leader.InSession(leader.PID+1) {
		t.Fatal("a session is named for another process or by another ID")
	}
}
