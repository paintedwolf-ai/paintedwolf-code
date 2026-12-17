//go:build unix

package exec

import (
	"bytes"
	"errors"
	"os/exec"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// closeChild is a terminal child behaviour that does not end on its own when
// asked to stop.
type closeChild struct {
	name   string
	script string
	// exited children have ended, unreaped, before Close runs.
	exited bool
	// ignoresTerm children survive SIGTERM.
	ignoresTerm bool
}

// closeFault is a way the guard can fail to stop or observe the leader.
type closeFault struct {
	name string
	// apply installs the fault after launch; it returns the step Close follows.
	apply func(t *testing.T, s *ptySession, g *unixGuard) (beforeClose func())
	// unverifiable faults leave no way to identify the leader.
	unverifiable bool
	// refusesTerm faults let no termination reach the leader before Close.
	refusesTerm bool
}

var closeChildren = []closeChild{
	{name: "ignores input", script: "printf ready; exec cat >/dev/null"},
	{name: "ignores SIGTERM", script: "trap '' TERM; printf ready; exec cat >/dev/null", ignoresTerm: true},
	{name: "already exited", script: "exit 0", exited: true},
}

var closeFaults = []closeFault{
	{name: "no fault", apply: func(*testing.T, *ptySession, *unixGuard) func() { return nil }},
	{name: "exit not observed", apply: unobservedExit},
	{name: "termination refused", apply: refusedTermination, refusesTerm: true},
	{name: "lookup fails", apply: failedLookup, refusesTerm: true, unverifiable: true},
}

// Close always returns. It reports a verified stop, after which the leader has
// ended, unless the leader may still run and cannot be identified; only then
// does it report an uncertain stop.
func TestPTYCloseReturnsVerifiedOrUncertainStop(t *testing.T) {
	t.Parallel()
	for _, child := range closeChildren {
		for _, fault := range closeFaults {
			t.Run(child.name+"/"+fault.name, func(t *testing.T) {
				t.Parallel()
				session, guard, leader := startGuardedPTY(t, child)
				if before := fault.apply(t, session, guard); before != nil {
					before()
				}
				err := session.Close()
				if fault.unverifiable && !child.exited {
					if !errors.Is(err, ErrStopUnconfirmed) {
						t.Fatalf("close error = %v, want ErrStopUnconfirmed", err)
					}
					return
				}
				testutil.FailErr(t, "close", err)
				assertEnding(t, child, fault, session.Wait())
				if !leader.Ended() {
					t.Fatal("leader still exists after a verified Close")
				}
			})
		}
	}
}

// startGuardedPTY runs child on a terminal under an unsupervised guard, so the
// guard's ops decide every signal on Linux and Darwin alike, and returns once
// the child is in its steady state.
func startGuardedPTY(t *testing.T, child closeChild) (*ptySession, *unixGuard, osprocess.Incarnation) {
	t.Helper()
	raw, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	guard := raw.(*unixGuard)
	cmd := exec.Command("/bin/sh", "-c", child.script)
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
		_ = main.Close()
	})
	if child.exited {
		if !awaitLeaderExit(cmd.Process.Pid) {
			t.Fatal("child exit not observed")
		}
		return session, guard, leader
	}
	var out []byte
	buf := make([]byte, 64)
	for !bytes.Contains(out, []byte("ready")) {
		n, err := main.Read(buf)
		testutil.FailErr(t, "read readiness", err)
		out = append(out, buf[:n]...)
	}
	return session, guard, leader
}

// unobservedExit parks a waiter past an exit wait that observed nothing, the
// state a failed kqueue leaves on Darwin, before Close signals the leader.
func unobservedExit(_ *testing.T, s *ptySession, g *unixGuard) func() {
	snapshotted := make(chan struct{})
	var once sync.Once
	members := g.ops.sessionMembers
	g.ops.awaitExit = func(int) bool { return false }
	g.ops.sessionMembers = func(pid int) []int {
		// The waiter's snapshot holds the guard lock, so Close signals after it.
		once.Do(func() { close(snapshotted) })
		return members(pid)
	}
	go func() { _ = s.Wait() }()
	return func() { <-snapshotted }
}

// refusedTermination lets the termination and its grace SIGKILL reach nothing,
// then lets signals through again for Close.
func refusedTermination(_ *testing.T, s *ptySession, g *unixGuard) func() {
	var accept atomic.Bool
	signalProcess, signalGroup := g.ops.signalProcess, g.ops.signalGroup
	g.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if !accept.Load() {
			return syscall.ESRCH
		}
		return signalProcess(inc, sig)
	}
	g.ops.signalGroup = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if !accept.Load() {
			return syscall.ESRCH
		}
		return signalGroup(inc, sig)
	}
	return func() {
		s.Kill()
		g.kill(s.cmd)
		accept.Store(true)
	}
}

// failedLookup refuses every signal and every incarnation lookup.
func failedLookup(_ *testing.T, _ *ptySession, g *unixGuard) func() {
	refuse := func(osprocess.Incarnation, syscall.Signal) error { return syscall.ESRCH }
	g.ops.signalProcess = refuse
	g.ops.signalGroup = refuse
	g.ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return osprocess.Incarnation{}, false }
	return nil
}

// assertEnding checks how the leader ended: an exited child keeps its own
// status, and a running one ends by SIGKILL whenever SIGTERM could not end it.
func assertEnding(t *testing.T, child closeChild, fault closeFault, waitErr error) {
	t.Helper()
	if child.exited {
		testutil.FailErr(t, "wait for exited child", waitErr)
		return
	}
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) {
		t.Fatalf("wait error = %v, want a signalled exit", waitErr)
	}
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		t.Fatalf("wait status = %v, want a signalled exit", exitErr.ProcessState)
	}
	want := syscall.SIGTERM
	if child.ignoresTerm || fault.refusesTerm {
		want = syscall.SIGKILL
	}
	if status.Signal() != want {
		t.Fatalf("leader ended by %v, want %v", status.Signal(), want)
	}
}
