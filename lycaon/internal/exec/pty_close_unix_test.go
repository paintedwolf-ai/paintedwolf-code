//go:build unix

package exec

import (
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// startGuardedPTY runs a terminal child that discards its input and never exits
// on its own, under an unsupervised guard so that the guard's ops decide every
// signal on Linux and Darwin alike.
func startGuardedPTY(t *testing.T) (*ptySession, *unixGuard, osprocess.Incarnation) {
	t.Helper()
	raw, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	guard := raw.(*unixGuard)
	cmd := exec.Command("/bin/sh", "-c", "exec cat >/dev/null")
	main, err := startWithPTY(cmd, normalizeWinSize(WinSize{}))
	testutil.FailErr(t, "start pty", err)
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
	leader, ok := osprocess.IncarnationOf(cmd.Process.Pid)
	if !ok {
		t.Fatal("leader incarnation unreadable")
	}
	session := &ptySession{main: main, cmd: cmd, guard: guard}
	t.Cleanup(func() {
		_ = osprocess.Signal(leader, syscall.SIGKILL)
		_ = session.Wait()
	})
	return session, guard, leader
}

func signalledBy(t *testing.T, err error) syscall.Signal {
	t.Helper()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("wait error = %v, want a signalled exit", err)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		t.Fatalf("wait status = %v, want a signalled exit", exitErr.ProcessState)
	}
	return status.Signal()
}

// A waiter that could not observe the leader's exit must leave it signallable:
// Close then terminates the leader the waiter is blocked on.
func TestPTYCloseEndsLeaderWhoseExitWasNotObserved(t *testing.T) {
	session, guard, leader := startGuardedPTY(t)
	snapshotted := make(chan struct{})
	var once sync.Once
	members := guard.ops.sessionMembers
	guard.ops.awaitExit = func(int) bool { return false }
	guard.ops.sessionMembers = func(pid int) []int {
		// The waiter's snapshot holds the guard lock, so Close signals after it.
		once.Do(func() { close(snapshotted) })
		return members(pid)
	}

	waited := make(chan error, 1)
	go func() { waited <- session.Wait() }()
	<-snapshotted

	testutil.FailErr(t, "close", session.Close())
	if sig := signalledBy(t, <-waited); sig != syscall.SIGTERM {
		t.Fatalf("leader ended by %v, want SIGTERM", sig)
	}
	if !leader.Ended() {
		t.Fatal("leader still exists after Close")
	}
}

// When no termination signal reached the leader, Close sends a verified SIGKILL
// rather than waiting on a leader nothing will stop.
func TestPTYCloseEscalatesUndeliveredTermination(t *testing.T) {
	session, guard, leader := startGuardedPTY(t)
	var accept atomic.Bool
	var sent []syscall.Signal
	var sentMu sync.Mutex
	signalProcess := guard.ops.signalProcess
	signalGroup := guard.ops.signalGroup
	guard.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if !accept.Load() {
			return syscall.ESRCH
		}
		sentMu.Lock()
		sent = append(sent, sig)
		sentMu.Unlock()
		return signalProcess(inc, sig)
	}
	guard.ops.signalGroup = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if !accept.Load() {
			return syscall.ESRCH
		}
		return signalGroup(inc, sig)
	}

	// Termination and its grace SIGKILL both run and reach nothing.
	session.Kill()
	guard.kill(session.cmd)
	accept.Store(true)

	testutil.FailErr(t, "close", session.Close())
	if sig := signalledBy(t, session.Wait()); sig != syscall.SIGKILL {
		t.Fatalf("leader ended by %v, want SIGKILL", sig)
	}
	sentMu.Lock()
	defer sentMu.Unlock()
	if len(sent) == 0 || sent[0] != syscall.SIGKILL {
		t.Fatalf("signals accepted after the failed termination = %v, want SIGKILL first", sent)
	}
	if !leader.Ended() {
		t.Fatal("leader still exists after Close")
	}
}

// When the leader can be neither signalled nor identified, Close reports the
// uncertain stop instead of waiting for a leader that may never exit.
func TestPTYCloseReportsUnconfirmedStop(t *testing.T) {
	session, guard, leader := startGuardedPTY(t)
	refuse := func(osprocess.Incarnation, syscall.Signal) error { return syscall.ESRCH }
	guard.ops.signalProcess = refuse
	guard.ops.signalGroup = refuse
	guard.ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return osprocess.Incarnation{}, false }

	if err := session.Close(); !errors.Is(err, ErrStopUnconfirmed) {
		t.Fatalf("close error = %v, want ErrStopUnconfirmed", err)
	}
	// The hang-up from Close may already have ended the leader.
	_ = osprocess.Signal(leader, syscall.SIGKILL)
	_ = session.Wait()
	if !leader.Ended() {
		t.Fatal("leader still exists after it was killed")
	}
}
