//go:build unix

package exec

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"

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
// post-binding signal delivery on a PID whose session no longer matches.
func TestBindingAndSignalPathsProtectReusedPIDOutsideSession(t *testing.T) {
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

		testutil.FailErr(t, "guard wait", g.wait(cmd))
		if slices.Contains(g.snapshot, bystanderInc) {
			t.Fatalf("snapshotBeforeReap bound reused PID outside session: %+v", g.snapshot)
		}
		g.kill(cmd)
		if !bystanderInc.Alive() {
			t.Fatal("reused PID outside session was killed after snapshotBeforeReap")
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

		g.mu.Lock()
		members := g.scanSessionLocked(g.leader)
		g.mu.Unlock()
		if slices.Contains(members, bystanderInc) {
			t.Fatalf("scanSessionLocked bound reused PID outside session: %+v", members)
		}

		g.terminate(cmd)
		if !bystanderInc.Alive() {
			t.Fatal("reused PID outside session was killed by signalLocked")
		}
	})

	t.Run("reaper scan and signals reject reused PID outside session", func(t *testing.T) {
		bystander, bystanderInc := startBystanderProcess(t)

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
		ops.sessionMembers = listing(bystander.Process.Pid)

		discovered, _ := scanSession(leaderInc.PID, leaderInc, ops.processTable)
		if slices.Contains(discovered, bystanderInc) {
			t.Fatalf("reaper scan bound reused PID outside session: %+v", discovered)
		}

		// Also verify reapWithOps spares bystander even if listed in sessionMembers
		// or passed as a member registration whose session does not match leaderInc.PID.
		lines := fmt.Sprintf("+g%d:%d\n+m%d:%d:%d\n",
			leaderInc.PID, leaderInc.Start,
			leaderInc.PID, bystanderInc.PID, bystanderInc.Start)
		reapWithOps(strings.NewReader(lines), ops)
		if !bystanderInc.Alive() {
			t.Fatal("reaper killed bystander outside session despite matching incarnation")
		}
	})

	t.Run("guard signal path rejects pre-recorded member outside session", func(t *testing.T) {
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
		testutil.FailErr(t, "guard wait", g.wait(cmd))

		// Even if bystander's exact (PID, Start) is in snapshot, signal delivery
		// must require session agreement and spare bystander.
		g.mu.Lock()
		g.snapshot = appendIncarnation(g.snapshot, bystanderInc)
		g.mu.Unlock()
		g.ops.sessionMembers = listing()

		g.kill(cmd)
		if !bystanderInc.Alive() {
			t.Fatalf("guard killed bystander (pid=%d) outside session %d despite matching incarnation",
				bystander.Process.Pid, g.leader.PID)
		}
	})
}
