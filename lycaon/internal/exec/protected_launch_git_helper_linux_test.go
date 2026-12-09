//go:build linux

package exec

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/githelper"
	"github.com/lycaon/lycaon/internal/launchbroker"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVerifyProtectedGitHelperFailClosed(t *testing.T) {
	served := githelper.ServedProcess{PID: 1000, Start: 123456}
	helper := "/opt/painted-wolf-code/bin/pw"
	gitBin := "/opt/painted-wolf-code/engine-root/gitengine/bin/git"

	if err := verifyProtectedGitHelper(protectedLaunch{protected: false}, 1001, helper, gitBin, served); err == nil {
		t.Fatal("unprotected launch state must fail closed")
	}
	if err := verifyProtectedGitHelper(protectedLaunch{protected: true, err: errors.New("broken")}, 1001, helper, gitBin, served); err == nil {
		t.Fatal("errored protected launch state must fail closed")
	}
	if err := verifyProtectedGitHelper(protectedLaunch{protected: true}, 1001, helper, gitBin, served); err == nil {
		t.Fatal("nil broker must fail closed")
	}

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("socketpair: %v", err)
	}
	client := os.NewFile(uintptr(pair[0]), "client")
	done := make(chan struct{})
	defer func() {
		_ = client.Close()
		<-done
	}()

	go func() {
		defer close(done)
		defer func() { _ = unix.Close(pair[1]) }()
		payload := make([]byte, launchbroker.MaxRequest+1)
		control := make([]byte, launchbroker.ControlSpace())
		for _, want := range []bool{true, false} {
			n, oobn, _, _, err := unix.Recvmsg(pair[1], payload, control, unix.MSG_CMSG_CLOEXEC)
			if err != nil {
				return
			}
			_, fds, err := launchbroker.Decode(payload[:n], control[:oobn])
			if err != nil {
				return
			}
			launchbroker.SendEvent(fds[0], launchbroker.Event{
				GitHelper: &launchbroker.GitHelperMatch{Verified: want},
			})
			for _, fd := range fds {
				_ = unix.Close(fd)
			}
		}
	}()

	state := protectedLaunch{protected: true, broker: client}
	if err := verifyProtectedGitHelper(state, 1001, helper, gitBin, served); err != nil {
		t.Fatalf("expected positive verification, got err=%v", err)
	}
	if err := verifyProtectedGitHelper(state, 1001, helper, gitBin, served); err == nil {
		t.Fatal("Verified=false must fail closed")
	}
}

func TestSupervisorStartupReportsSupervisedPID(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	cmd := &exec.Cmd{Path: "/bin/true"}
	supervisorStarts.Store(cmd, supervisorStart{read: r, write: w, target: "/bin/true"})
	if err := reportLaunch(w, nil); err != nil {
		t.Fatalf("reportLaunch: %v", err)
	}
	if err := supervisorStartupError(cmd); err != nil {
		t.Fatalf("supervisorStartupError: %v", err)
	}
	if got := peekSupervisorPID(cmd); got != os.Getpid() {
		t.Fatalf("peekSupervisorPID = %d, want %d", got, os.Getpid())
	}
	if got := takeSupervisorPID(cmd); got != os.Getpid() {
		t.Fatalf("takeSupervisorPID = %d, want %d", got, os.Getpid())
	}
	if again := peekSupervisorPID(cmd); again != 0 {
		t.Fatalf("peekSupervisorPID after take = %d, want 0", again)
	}
	if again := takeSupervisorPID(cmd); again != 0 {
		t.Fatalf("second takeSupervisorPID = %d, want 0", again)
	}
}

func TestUnrelayedAsyncPipelineReportsTheSupervisorPID(t *testing.T) {
	var output bytes.Buffer
	var notified []int
	stages := []Stage{{Name: "sh", Args: []string{"-c", `printf '%s\n' "$PPID"`}}}
	run, err := StartPipelineAsync(t.Context(), stages, ExecOpts{
		Launch: HostLaunch("exec test"), Started: func(pid int) { notified = append(notified, pid) },
	}, &output, nil)
	testutil.FailErr(t, "start pipeline", err)
	_, err = run.Wait()
	testutil.FailErr(t, "wait for pipeline", err)
	supervisorPID, err := strconv.Atoi(strings.TrimSpace(output.String()))
	testutil.FailErr(t, "parse the stage's parent PID", err)
	if supervisorPID <= 0 || run.PID() != supervisorPID || run.ServedPID() != supervisorPID || len(notified) == 0 {
		t.Fatalf("stage parent PID %d, process PID %d, served PID %d, notifications %v", supervisorPID, run.PID(), run.ServedPID(), notified)
	}
	for _, pid := range notified {
		if pid != supervisorPID {
			t.Fatalf("start notified with PID %d, want %d", pid, supervisorPID)
		}
	}
}
