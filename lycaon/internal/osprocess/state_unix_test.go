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
	wrongStart := osprocess.Incarnation{PID: inc.PID, Start: inc.Start - 1}
	if got := osprocess.StateOf(inc); got != osprocess.StateRunning {
		t.Fatalf("initial state = %v, want StateRunning", got)
	}
	if got := osprocess.StateOf(wrongStart); got != osprocess.StateExited {
		t.Fatalf("mismatched incarnation while running = %v, want StateExited", got)
	}
	testutil.FailErr(t, "SIGSTOP", osprocess.Signal(inc, syscall.SIGSTOP))
	testutil.WaitFor(t, "process reaches StateStopped", func() bool {
		return osprocess.StateOf(inc) == osprocess.StateStopped
	})
	if got := osprocess.StateOf(wrongStart); got != osprocess.StateExited {
		t.Fatalf("mismatched incarnation while stopped = %v, want StateExited", got)
	}
	testutil.FailErr(t, "SIGKILL", osprocess.Signal(inc, syscall.SIGKILL))
	err := cmd.Wait()
	waited = true
	if err == nil {
		t.Fatal("killed sleep exited 0")
	}
	if got := osprocess.StateOf(inc); got != osprocess.StateExited {
		t.Fatalf("post-exit state = %v, want StateExited", got)
	}
	if got := osprocess.StateOf(wrongStart); got != osprocess.StateExited {
		t.Fatalf("mismatched incarnation state = %v, want StateExited", got)
	}
	if got := osprocess.StateOf(osprocess.Incarnation{}); got != osprocess.StateExited {
		t.Fatalf("zero incarnation state = %v, want StateExited", got)
	}
}

func TestSessionMembershipFollowsTheProcess(t *testing.T) {
	cmd := exec.Command("sleep", "30")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start session leader", cmd.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	inc, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("leader incarnation unavailable")
	}
	members, status := osprocess.SessionMembers(inc.PID)
	if status != osprocess.SessionListingComplete {
		t.Fatalf("SessionMembers status = %v, want SessionListingComplete", status)
	}
	found := false
	for _, pid := range members {
		if pid == inc.PID {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("session %d members = %v, want leader %d", inc.PID, members, inc.PID)
	}
	gotInc, inspection := osprocess.InspectSessionMember(inc.PID, inc.PID)
	if inspection != osprocess.SessionMemberVerified || gotInc != inc {
		t.Fatalf("InspectSessionMember(leader, leader.PID) = (%+v, %v), want (%+v, SessionMemberVerified)", gotInc, inspection, inc)
	}
	if _, got := osprocess.InspectSessionMember(inc.PID, inc.PID+1); got != osprocess.SessionMemberAbsentOrReplaced {
		t.Fatalf("InspectSessionMember(leader, wrongSID) = %v, want SessionMemberAbsentOrReplaced", got)
	}
	if _, got := osprocess.InspectSessionMember(0, inc.PID); got != osprocess.SessionMemberAbsentOrReplaced {
		t.Fatalf("InspectSessionMember(0, sid) = %v, want SessionMemberAbsentOrReplaced", got)
	}
	if _, status := osprocess.SessionMembers(0); status != osprocess.SessionListingFailed {
		t.Fatalf("SessionMembers(0) status = %v, want SessionListingFailed", status)
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	waited = true
	if _, got := osprocess.InspectSessionMember(inc.PID, inc.PID); got != osprocess.SessionMemberAbsentOrReplaced {
		t.Fatalf("InspectSessionMember(exited, sid) = %v, want SessionMemberAbsentOrReplaced", got)
	}
}
