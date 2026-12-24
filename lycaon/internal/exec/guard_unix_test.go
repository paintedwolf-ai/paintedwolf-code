//go:build unix

package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// detachHelperEnv starts a descendant in a separate process group.
const detachHelperEnv = "PW_TEST_DETACH_HELPER"

func TestUnixGuardKillsGroupAfterLeaderIsReaped(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	defer guard.release()

	// The descendant remains alive after its leader exits.
	script := fmt.Sprintf("sh -c 'echo $$ > %s; sleep 30' & exit 0", pidFile)
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))

	grandchild := waitForPIDFile(t, pidFile)

	// Reap the leader through the guard before killing.
	_ = guard.wait(cmd)

	guard.kill(cmd)

	waitForProcessGone(t, grandchild)
}

// listing answers a session scan with pids, whatever session they belong to.
func listing(pids ...int) func(int) ([]int, osprocess.SessionListingStatus) {
	return func(int) ([]int, osprocess.SessionListingStatus) { return pids, osprocess.SessionListingComplete }
}

func TestReapedSessionReuseNeverSignalsStandInProcess(t *testing.T) {
	bystander := exec.Command("cat")
	stdin, err := bystander.StdinPipe()
	testutil.FailErr(t, "bystander stdin", err)
	defer func() { _ = stdin.Close() }()
	testutil.FailErr(t, "start bystander", bystander.Start())
	defer func() {
		if bystander.ProcessState == nil {
			_ = bystander.Process.Kill()
			_ = bystander.Wait()
		}
	}()
	bystanderInc, ok := osprocess.IncarnationOf(bystander.Process.Pid)
	if !ok {
		t.Fatal("failed to read bystander incarnation")
	}

	t.Run("release and fallback timer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rawGuard, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		g := rawGuard.(*unixGuard)

		cmd := exec.CommandContext(ctx, "true")
		g.configure(cmd)
		testutil.FailErr(t, "start leader", cmd.Start())
		testutil.FailErr(t, "onStarted", g.onStarted(cmd))
		testutil.FailErr(t, "guard wait", g.wait(cmd))

		// Simulate the emptied session ID being reused by bystander after reap.
		var groupSignals []osprocess.Incarnation
		g.ops.sessionMembers = listing(bystander.Process.Pid)
		g.ops.signalGroup = func(leader osprocess.Incarnation, sig syscall.Signal) error {
			groupSignals = append(groupSignals, leader)
			return osprocess.SignalGroup(leader, sig)
		}

		// Simulate the TerminateGrace fallback timer firing after reap, then release.
		g.kill(cmd)
		g.release()

		if len(groupSignals) != 0 {
			t.Fatalf("post-reap guard signalled group %+v", groupSignals)
		}
		if !bystanderInc.Alive() {
			t.Fatal("stand-in process in reused session was killed by post-reap guard")
		}
	})

	t.Run("RunInOwnGroup", func(t *testing.T) {
		cmd, cleanup, err := PrepareCommand(context.Background(), "true", nil, ExecOpts{Launch: HostLaunch("exec test")})
		testutil.FailErr(t, "PrepareCommand", err)
		defer cleanup()
		testutil.FailErr(t, "RunInOwnGroup", RunInOwnGroup(t.Context(), cmd))
		if !bystanderInc.Alive() {
			t.Fatal("bystander died after RunInOwnGroup")
		}
	})

	t.Run("terminateWired after first stage reaped", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		rawGuard0, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard 0", err)
		g0 := rawGuard0.(*unixGuard)
		cmd0 := exec.CommandContext(ctx, "true")
		g0.configure(cmd0)
		testutil.FailErr(t, "start stage 0", cmd0.Start())
		testutil.FailErr(t, "onStarted stage 0", g0.onStarted(cmd0))

		rawGuard1, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard 1", err)
		cmd1 := exec.CommandContext(ctx, "cat")
		stdin1, err := cmd1.StdinPipe()
		testutil.FailErr(t, "stage 1 stdin", err)
		defer func() { _ = stdin1.Close() }()
		rawGuard1.configure(cmd1)
		testutil.FailErr(t, "start stage 1", cmd1.Start())
		testutil.FailErr(t, "onStarted stage 1", rawGuard1.onStarted(cmd1))

		// Stage 0 finishes and is reaped while stage 1 is still running; its
		// session ID is then taken by bystander before terminateWired runs.
		stage0Reaped := make(chan struct{})
		origWait := g0.ops.awaitExit
		g0.ops.awaitExit = func(pid int) bool {
			exited := origWait(pid)
			close(stage0Reaped)
			return exited
		}
		g0.ops.sessionMembers = func(sid int) ([]int, osprocess.SessionListingStatus) {
			select {
			case <-stage0Reaped:
				return listing(bystander.Process.Pid)(sid)
			default:
				return listing()(sid)
			}
		}

		wired := []wiredStage{
			{cmd: cmd0, guard: g0, cleanup: func() {}},
			{cmd: cmd1, guard: rawGuard1, cleanup: func() {}},
		}
		defer releaseWired(wired)

		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = waitWiredStages(ctx, wired)
		}()

		<-stage0Reaped
		// Wait until stage 0 has marked itself reaped under g0.mu.
		testutil.WaitFor(t, "the guard reaps the session", func() bool {
			g0.mu.Lock()
			defer g0.mu.Unlock()
			return g0.reaped
		})
		cancel()
		_ = stdin1.Close()
		<-done

		if !bystanderInc.Alive() {
			t.Fatal("terminateWired signalled stand-in process in stage 0's reused session")
		}
	})
}

func TestMemberReplacedBetweenScanAndSignalReceivesNoSignal(t *testing.T) {
	bystander := exec.Command("cat")
	stdin, err := bystander.StdinPipe()
	testutil.FailErr(t, "bystander stdin", err)
	defer func() { _ = stdin.Close() }()
	testutil.FailErr(t, "start bystander", bystander.Start())
	defer func() {
		if bystander.ProcessState == nil {
			_ = bystander.Process.Kill()
			_ = bystander.Wait()
		}
	}()
	bystanderInc, ok := osprocess.IncarnationOf(bystander.Process.Pid)
	if !ok {
		t.Fatal("failed to read bystander incarnation")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rawGuard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	g := rawGuard.(*unixGuard)
	defer g.release()

	cmd := exec.CommandContext(ctx, "true")
	g.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "onStarted", g.onStarted(cmd))

	// During the pre-reap snapshot, the member PID was observed in the leader's
	// session with an earlier start timestamp; before signal delivery it exited
	// and bystander took its PID.
	g.ops.sessionMembers = listing(bystander.Process.Pid)
	g.ops.inspectSessionMember = func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
		if pid == bystander.Process.Pid && sid == g.leader.PID {
			return osprocess.Incarnation{PID: pid, Start: bystanderInc.Start - 1}, osprocess.SessionMemberVerified
		}
		return osprocess.InspectSessionMember(pid, sid)
	}

	testutil.FailErr(t, "guard wait", g.wait(cmd))
	g.kill(cmd)

	if !bystanderInc.Alive() {
		t.Fatal("bystander with reassigned PID and newer start time was signalled")
	}
}

func TestRunPipelineTimeoutKillsDescendants(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")

	script := fmt.Sprintf("sh -c 'echo $$ > %s; sleep 30' & sleep 30", pidFile)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = RunPipeline(context.Background(), []Stage{{Name: "sh", Args: []string{"-c", script}}},
			ExecOpts{Launch: HostLaunch("exec test"), Dir: dir, Timeout: 500 * time.Millisecond})
	}()

	grandchild := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(grandchild, syscall.SIGKILL) })
	testutil.AwaitClosed(t, "the pipeline returns at its timeout", done)
	waitForProcessGone(t, grandchild)
}

// An escaped descendant cannot hold the caller past the wait deadline.
func TestRunPipelineReturnsWhenDescendantEscapesProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "detached.pid")

	self, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	// The detached helper inherits the pipeline's stdout, which is what holds
	// Wait open once the leader is gone.
	script := fmt.Sprintf("%s -test.run=TestExecDetachHelperProcess -test.v=false & while [ ! -s %s ]; do sleep 0.01; done; exit 0",
		strconv.Quote(self), strconv.Quote(pidFile))

	const waitDelay = 50 * time.Millisecond
	done := make(chan struct{})
	var (
		res    *PipelineResult
		runErr error
	)
	go func() {
		defer close(done)
		res, runErr = runPipeline(context.Background(), []Stage{{Name: "sh", Args: []string{"-c", script}}}, ExecOpts{Launch: HostLaunch("exec test"),
			Dir:       dir,
			Timeout:   2 * time.Second,
			InlineEnv: map[string]string{detachHelperEnv: pidFile},
		}, waitDelay)
	}()

	detached := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(detached, syscall.SIGKILL) })

	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("RunPipeline blocked on a descendant that left the process group")
	}
	if runErr != nil || res == nil || res.TimedOut {
		t.Fatalf("RunPipeline res=%+v err=%v, want waitDelay pipe release before 2s command timeout", res, runErr)
	}
}

// TestExecDetachHelperProcess is the detached descendant, not a test. It runs
// only when the parent case re-execs this binary with detachHelperEnv set.
func TestExecDetachHelperProcess(t *testing.T) {
	pidFile := strings.TrimSpace(os.Getenv(detachHelperEnv))
	if pidFile == "" {
		t.Skip("helper process for TestRunPipelineReturnsWhenDescendantEscapesProcessGroup")
	}
	if _, err := syscall.Setsid(); err != nil {
		fmt.Fprintf(os.Stderr, "setsid: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write pid: %v\n", err)
		os.Exit(1)
	}
	// Hold inherited stdout past the deadline.
	// os.Exit avoids test-runner output in the captured stream.
	time.Sleep(90 * time.Second)
	os.Exit(0)
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	var pid int
	testutil.WaitFor(t, "the descendant reports its pid at "+path, func() bool {
		raw, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && pid > 0
	})
	return pid
}

func waitForProcessGone(t testing.TB, pid int) {
	t.Helper()
	testutil.WaitFor(t, fmt.Sprintf("process %d exits", pid), func() bool { return !osprocess.Alive(pid) })
}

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
	g.ops.sessionMembers = func(pid int) ([]int, osprocess.SessionListingStatus) {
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
	signalProcess, signalGroup, signalMember := g.ops.signalProcess, g.ops.signalGroup, g.ops.signalSessionMember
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
	g.ops.signalSessionMember = func(inc osprocess.Incarnation, sid int, sig syscall.Signal) error {
		if !accept.Load() {
			return syscall.ESRCH
		}
		return signalMember(inc, sid, sig)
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
	g.ops.signalSessionMember = func(osprocess.Incarnation, int, syscall.Signal) error { return syscall.ESRCH }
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

// Partial delivery to a group or snapshot descendant sweeps the tree without
// falsely confirming that the unreachable leader accepted termination.
func TestPTYCloseReturnsUnconfirmedOnPartialDescendantDelivery(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "descendant.pid")
	child := closeChild{
		name:        "leader with descendant",
		script:      fmt.Sprintf("(sleep 60 & echo $! > %s) & wait; trap '' HUP TERM; printf ready; exec sleep 60", strconv.Quote(pidFile)),
		ignoresTerm: true,
	}
	session, guard, leader := startGuardedPTY(t, child)
	descendant := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(descendant, syscall.SIGKILL) })

	var descendantSignaled atomic.Bool
	signalMember := guard.ops.signalSessionMember
	// Simulate group acceptance by a descendant while direct delivery to the
	// leader itself is refused; descendant signals still run for tree cleanup.
	guard.ops.signalGroup = func(osprocess.Incarnation, syscall.Signal) error { return nil }
	guard.ops.signalProcess = func(osprocess.Incarnation, syscall.Signal) error { return syscall.EPERM }
	guard.ops.signalSessionMember = func(inc osprocess.Incarnation, sid int, sig syscall.Signal) error {
		err := signalMember(inc, sid, sig)
		if inc.PID == descendant && err == nil {
			descendantSignaled.Store(true)
		}
		return err
	}

	err := session.Close()
	if !errors.Is(err, ErrStopUnconfirmed) {
		t.Fatalf("close error = %v, want ErrStopUnconfirmed", err)
	}
	if !descendantSignaled.Load() {
		t.Fatal("descendant was not signalled during tree cleanup")
	}
	waitForProcessGone(t, descendant)
	if leader.Ended() {
		t.Fatal("leader ended despite refused leader signals")
	}

	testutil.FailErr(t, "kill leader for background settlement", osprocess.Signal(leader, syscall.SIGKILL))
	_ = session.Wait()
	if !leader.Ended() {
		t.Fatal("leader still exists after background settlement")
	}
}

// Accepted SIGTERM preserves graceful termination while awaiting exit or
// escalation, and returns ErrStopUnconfirmed when hard escalation is rejected.
func TestPTYCloseAwaitsEscalationAfterAcceptedTerm(t *testing.T) {
	t.Parallel()
	ignoresTerm := closeChild{
		name:        "ignores SIGTERM",
		script:      "trap '' HUP TERM; printf ready; exec sleep 60",
		ignoresTerm: true,
	}

	interceptEscalation := func(t *testing.T, guard *unixGuard) <-chan func() {
		t.Helper()
		armed := make(chan func(), 1)
		guard.ops.afterFunc = func(d time.Duration, fn func()) func() bool {
			if d != TerminateGrace {
				t.Errorf("escalation grace = %v, want %v", d, TerminateGrace)
			}
			armed <- fn
			return func() bool { return true }
		}
		return armed
	}

	t.Run("unsupervised accepted TERM then rejected KILL", func(t *testing.T) {
		t.Parallel()
		session, guard, leader := startGuardedPTY(t, ignoresTerm)
		armed := interceptEscalation(t, guard)

		termDelivered := make(chan struct{})
		var termOnce sync.Once
		realSignal := guard.ops.signalProcess
		realGroup := guard.ops.signalGroup
		guard.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
			if inc == leader && sig == syscall.SIGKILL {
				return syscall.EPERM
			}
			err := realSignal(inc, sig)
			if inc == leader && sig == syscall.SIGTERM && err == nil {
				termOnce.Do(func() { close(termDelivered) })
			}
			return err
		}
		guard.ops.signalGroup = func(inc osprocess.Incarnation, sig syscall.Signal) error {
			if sig == syscall.SIGKILL {
				return syscall.EPERM
			}
			return realGroup(inc, sig)
		}

		closeErr := make(chan error, 1)
		go func() { closeErr <- session.Close() }()

		testutil.AwaitClosed(t, "leader accepts SIGTERM", termDelivered)
		escalate := testutil.Receive(t, "guard arms TerminateGrace escalation", armed)
		escalate()

		err := testutil.Receive(t, "Close returns after rejected SIGKILL", closeErr)
		if !errors.Is(err, ErrStopUnconfirmed) {
			t.Fatalf("close error = %v, want ErrStopUnconfirmed", err)
		}
		if leader.Ended() {
			t.Fatal("leader ended despite rejected SIGKILL")
		}

		testutil.FailErr(t, "kill leader for background settlement", osprocess.Signal(leader, syscall.SIGKILL))
		_ = session.Wait()
		if !leader.Ended() {
			t.Fatal("leader still exists after background settlement")
		}
	})

	t.Run("supervised accepted TERM then rejected hard escalation", func(t *testing.T) {
		t.Parallel()
		session, guard, leader := startGuardedPTY(t, ignoresTerm)
		guard.supervised = true
		armed := interceptEscalation(t, guard)

		termDelivered := make(chan struct{})
		var termOnce sync.Once
		guard.ops.signalSupervisor = func(inc osprocess.Incarnation, hard bool) error {
			if inc != leader {
				return syscall.ESRCH
			}
			if !hard {
				termOnce.Do(func() { close(termDelivered) })
				return nil
			}
			return syscall.EPERM
		}

		closeErr := make(chan error, 1)
		go func() { closeErr <- session.Close() }()

		testutil.AwaitClosed(t, "supervisor accepts SIGTERM", termDelivered)
		escalate := testutil.Receive(t, "guard arms TerminateGrace escalation", armed)
		escalate()

		err := testutil.Receive(t, "Close returns after rejected supervised escalation", closeErr)
		if !errors.Is(err, ErrStopUnconfirmed) {
			t.Fatalf("close error = %v, want ErrStopUnconfirmed", err)
		}
		if leader.Ended() {
			t.Fatal("leader ended despite rejected supervised escalation")
		}

		testutil.FailErr(t, "kill leader for background settlement", osprocess.Signal(leader, syscall.SIGKILL))
		_ = session.Wait()
		if !leader.Ended() {
			t.Fatal("leader still exists after background settlement")
		}
	})

	t.Run("supervised accepted TERM then confirmed hard escalation", func(t *testing.T) {
		t.Parallel()
		session, guard, leader := startGuardedPTY(t, ignoresTerm)
		guard.supervised = true
		armed := interceptEscalation(t, guard)

		termDelivered := make(chan struct{})
		var termOnce sync.Once
		guard.ops.signalSupervisor = func(inc osprocess.Incarnation, hard bool) error {
			if inc != leader {
				return syscall.ESRCH
			}
			if !hard {
				termOnce.Do(func() { close(termDelivered) })
				return nil
			}
			return osprocess.Signal(inc, syscall.SIGKILL)
		}

		closeErr := make(chan error, 1)
		go func() { closeErr <- session.Close() }()

		testutil.AwaitClosed(t, "supervisor accepts SIGTERM", termDelivered)
		escalate := testutil.Receive(t, "guard arms TerminateGrace escalation", armed)
		escalate()

		err := testutil.Receive(t, "Close returns after confirmed supervised escalation", closeErr)
		testutil.FailErr(t, "close", err)
		if !leader.Ended() {
			t.Fatal("leader still exists after confirmed supervised Close")
		}
	})
}
