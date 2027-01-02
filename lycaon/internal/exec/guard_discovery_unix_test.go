//go:build unix

package exec

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func startBystanderProcess(t *testing.T) (*exec.Cmd, osprocess.Incarnation) {
	t.Helper()
	bystander := exec.Command("cat")
	bystander.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdin, err := bystander.StdinPipe()
	testutil.FailErr(t, "bystander stdin", err)
	t.Cleanup(func() { _ = stdin.Close() })
	testutil.FailErr(t, "start bystander", bystander.Start())
	t.Cleanup(func() {
		if bystander.ProcessState == nil {
			_ = bystander.Process.Kill()
			_ = bystander.Wait()
		}
	})
	inc, ok := osprocess.IncarnationOf(bystander.Process.Pid)
	if !ok {
		t.Fatal("failed to read bystander incarnation")
	}
	return bystander, inc
}

// TestBindingAndSignalPathsProtectReusedPIDOutsideSession verifies session and
// incarnation agreement at both binding and signal delivery across every path:
// snapshotBeforeReap, scanSessionLocked/signalLocked, the reaper, and
// post-binding signal delivery on a registered member versus a reused PID.
func TestBindingAndSignalPathsProtectReusedPIDOutsideSession(t *testing.T) {
	containsPID := func(list []osprocess.Incarnation, pid int) bool {
		return slices.ContainsFunc(list, func(inc osprocess.Incarnation) bool { return inc.PID == pid })
	}

	t.Run("snapshotBeforeReap rejects reused PID outside session", func(t *testing.T) {
		bystander, bystanderInc := startBystanderProcess(t)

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

		// Simulate PID reuse between enumeration and binding: session listing
		// reports bystander's PID, which belongs to bystander's own session.
		g.ops.sessionMembers = listing(bystander.Process.Pid)
		signaled := recordDeliveredSignals(&g.ops.processTable)

		testutil.FailErr(t, "guard wait", g.wait(cmd))
		if slices.Contains(g.snapshot, bystanderInc) {
			t.Fatalf("snapshotBeforeReap bound reused PID outside session: %+v", g.snapshot)
		}
		g.kill(cmd)
		if containsPID(signaled(), bystanderInc.PID) {
			t.Fatalf("reused PID outside session was signaled after snapshotBeforeReap: %+v", signaled())
		}
	})

	t.Run("scanSessionLocked and signalLocked reject reused PID outside session", func(t *testing.T) {
		bystander, bystanderInc := startBystanderProcess(t)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rawGuard, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		g := rawGuard.(*unixGuard)

		cmd := exec.CommandContext(ctx, "sleep", "30")
		g.configure(cmd)
		testutil.FailErr(t, "start leader", cmd.Start())
		testutil.FailErr(t, "onStarted", g.onStarted(cmd))
		defer func() {
			g.kill(cmd)
			_ = g.wait(cmd)
			g.release()
		}()

		g.ops.sessionMembers = listing(bystander.Process.Pid)
		signaled := recordDeliveredSignals(&g.ops.processTable)

		g.mu.Lock()
		members := g.scanSessionLocked(g.leader)
		g.mu.Unlock()
		if slices.Contains(members, bystanderInc) {
			t.Fatalf("scanSessionLocked bound reused PID outside session: %+v", members)
		}

		g.terminate(cmd)
		if containsPID(signaled(), bystanderInc.PID) {
			t.Fatalf("reused PID outside session was signaled by signalLocked: %+v", signaled())
		}
	})

	t.Run("reaper stops registered member in another session and spares reused PID", func(t *testing.T) {
		bystander, bystanderInc := startBystanderProcess(t)
		_, registeredInc := startBystanderProcess(t)

		leaderCmd := exec.Command("cat")
		leaderCmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		stdin, err := leaderCmd.StdinPipe()
		testutil.FailErr(t, "leader stdin", err)
		defer func() { _ = stdin.Close() }()
		testutil.FailErr(t, "start leader", leaderCmd.Start())
		defer func() {
			if leaderCmd.ProcessState == nil {
				_ = leaderCmd.Process.Kill()
				_ = leaderCmd.Wait()
			}
		}()
		leaderInc, ok := osprocess.IncarnationOf(leaderCmd.Process.Pid)
		if !ok {
			t.Fatal("failed to read leader incarnation")
		}

		ops := defaultReaperOps()
		ops.stopPoll = func(time.Duration) {}
		ops.sessionMembers = listing(bystander.Process.Pid)
		signaled := recordDeliveredSignals(&ops.processTable)

		discovered, _ := scanSession(leaderInc.PID, leaderInc, ops.processTable)
		if slices.Contains(discovered, bystanderInc) {
			t.Fatalf("reaper scan bound reused PID outside session: %+v", discovered)
		}

		// A registered member with the same start time is stopped even after
		// moving to another session; a reused PID with an older start time is spared.
		reusedInc := osprocess.Incarnation{PID: bystanderInc.PID, Start: bystanderInc.Start - 1}
		lines := fmt.Sprintf("+g%d:%d\n+m%d:%d:%d\n+m%d:%d:%d\n",
			leaderInc.PID, leaderInc.Start,
			leaderInc.PID, reusedInc.PID, reusedInc.Start,
			leaderInc.PID, registeredInc.PID, registeredInc.Start)
		reapWithOps(strings.NewReader(lines), ops)
		got := signaled()
		if !slices.Contains(got, registeredInc) {
			t.Fatalf("reaper did not signal registered member %+v; signaled=%+v", registeredInc, got)
		}
		if containsPID(got, bystanderInc.PID) {
			t.Fatalf("reaper signaled reused PID %d despite older registered start time; signaled=%+v", bystanderInc.PID, got)
		}
	})

	t.Run("guard signal path stops registered member in another session and spares reused PID", func(t *testing.T) {
		_, bystanderInc := startBystanderProcess(t)
		_, registeredInc := startBystanderProcess(t)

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
		testutil.FailErr(t, "guard wait", g.wait(cmd))

		reusedInc := osprocess.Incarnation{PID: bystanderInc.PID, Start: bystanderInc.Start - 1}
		g.mu.Lock()
		g.snapshot = appendIncarnation(g.snapshot, reusedInc)
		g.snapshot = appendIncarnation(g.snapshot, registeredInc)
		g.mu.Unlock()
		g.ops.sessionMembers = listing()
		signaled := recordDeliveredSignals(&g.ops.processTable)

		g.kill(cmd)
		got := signaled()
		if !slices.Contains(got, registeredInc) {
			t.Fatalf("guard did not signal registered member %+v; signaled=%+v", registeredInc, got)
		}
		if containsPID(got, bystanderInc.PID) {
			t.Fatalf("guard signaled reused PID %d despite older start time; signaled=%+v", bystanderInc.PID, got)
		}
	})
}

// recordDeliveredSignals lists the processes that a signal of the table reached.
func recordDeliveredSignals(table *processTable) func() []osprocess.Incarnation {
	var (
		mu       sync.Mutex
		signaled []osprocess.Incarnation
	)
	base := table.signalProcess
	table.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		err := base(inc, sig)
		if err == nil {
			mu.Lock()
			signaled = append(signaled, inc)
			mu.Unlock()
		}
		return err
	}
	return func() []osprocess.Incarnation {
		mu.Lock()
		defer mu.Unlock()
		return append([]osprocess.Incarnation(nil), signaled...)
	}
}
