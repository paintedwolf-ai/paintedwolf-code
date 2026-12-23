//go:build unix

package exec

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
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

// TestSnapshotBeforeReapTransientListingFailureRetriesAndKillsDescendant injects
// a failed process-table listing immediately before leader reap. The guard must
// retry while the unreaped leader still reserves the session, bind the real
// background descendant, kill it, and settle cleanly.
func TestSnapshotBeforeReapTransientListingFailureRetriesAndKillsDescendant(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rawGuard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	g := rawGuard.(*unixGuard)

	script := fmt.Sprintf("sleep 30 & echo $! > %s; exit 0", strconv.Quote(pidFile))
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	g.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "onStarted", g.onStarted(cmd))

	childPID := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	untracked := false
	g.untrack = func() { untracked = true }
	var attempts atomic.Int32
	g.ops.sessionMembersChecked = func(sid int) ([]int, osprocess.SessionListingStatus) {
		if attempts.Add(1) == 1 {
			return nil, osprocess.SessionListingFailed
		}
		return osprocess.SessionMembersChecked(sid)
	}

	testutil.FailErr(t, "guard wait", g.wait(cmd))
	if attempts.Load() < 2 {
		t.Fatalf("pre-reap listing attempts = %d, want >= 2 after SessionListingFailed", attempts.Load())
	}
	if g.unresolved {
		t.Fatal("transient pre-reap listing failure remained unresolved after retry succeeded")
	}

	g.kill(cmd)
	g.release()

	waitForProcessGone(t, childPID)
	if !untracked {
		t.Fatal("release did not untrack after transient pre-reap failure recovered")
	}
}

// TestSnapshotBeforeReapPersistentListingFailurePreservesReaperTracking injects
// a persistent listing failure before reap and verifies the guard retries up to
// the pass bound, marks itself unresolved, and preserves reaper tracking.
func TestSnapshotBeforeReapPersistentListingFailurePreservesReaperTracking(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rawGuard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	g := rawGuard.(*unixGuard)

	script := fmt.Sprintf("sleep 30 & echo $! > %s; exit 0", strconv.Quote(pidFile))
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	g.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "onStarted", g.onStarted(cmd))

	childPID := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

	untracked := false
	g.untrack = func() { untracked = true }
	g.ops.stopPoll = func(time.Duration) {}
	var attempts atomic.Int32
	g.ops.sessionMembersChecked = func(int) ([]int, osprocess.SessionListingStatus) {
		attempts.Add(1)
		return nil, osprocess.SessionListingFailed
	}

	testutil.FailErr(t, "guard wait", g.wait(cmd))
	if attempts.Load() != reapedStopMaxPasses {
		t.Fatalf("pre-reap listing attempts = %d, want %d bounded retries", attempts.Load(), reapedStopMaxPasses)
	}
	if !g.unresolved {
		t.Fatal("persistent pre-reap listing failure did not mark guard unresolved")
	}

	g.kill(cmd)
	g.release()
	if untracked {
		t.Fatal("release untracked session despite persistent pre-reap listing failure")
	}
}

// TestSnapshotBeforeReapPartialListingRetriesAndPreservesEvidence verifies both
// transient partial listings before reap (recovered before reap) and persistent
// partial listings before reap (preserved witness enables post-reap sweep to
// discover and kill the omitted descendant while keeping ownership evidence).
func TestSnapshotBeforeReapPartialListingRetriesAndPreservesEvidence(t *testing.T) {
	t.Run("transient partial listing before reap retries and kills both children", func(t *testing.T) {
		dir := t.TempDir()
		pid1File := filepath.Join(dir, "child1.pid")
		pid2File := filepath.Join(dir, "child2.pid")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rawGuard, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		g := rawGuard.(*unixGuard)

		script := fmt.Sprintf("sleep 30 & echo $! > %s; sleep 30 & echo $! > %s; exit 0",
			strconv.Quote(pid1File), strconv.Quote(pid2File))
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		g.configure(cmd)
		testutil.FailErr(t, "start leader", cmd.Start())
		testutil.FailErr(t, "onStarted", g.onStarted(cmd))

		child1 := waitForPIDFile(t, pid1File)
		child2 := waitForPIDFile(t, pid2File)
		t.Cleanup(func() {
			_ = syscall.Kill(child1, syscall.SIGKILL)
			_ = syscall.Kill(child2, syscall.SIGKILL)
		})

		untracked := false
		g.untrack = func() { untracked = true }
		var attempts atomic.Int32
		g.ops.sessionMembersChecked = func(sid int) ([]int, osprocess.SessionListingStatus) {
			if attempts.Add(1) == 1 {
				return []int{child1}, osprocess.SessionListingIncomplete
			}
			return osprocess.SessionMembersChecked(sid)
		}

		testutil.FailErr(t, "guard wait", g.wait(cmd))
		if attempts.Load() < 2 {
			t.Fatalf("pre-reap listing attempts = %d, want >= 2 after SessionListingIncomplete", attempts.Load())
		}
		if g.unresolved {
			t.Fatal("transient partial listing before reap remained unresolved after retry succeeded")
		}

		g.kill(cmd)
		g.release()
		waitForProcessGone(t, child1)
		waitForProcessGone(t, child2)
		if !untracked {
			t.Fatal("release did not untrack after transient partial listing recovered")
		}
	})

	t.Run("persistent partial listing before reap preserves witness and kills omitted child during sweep", func(t *testing.T) {
		dir := t.TempDir()
		pid1File := filepath.Join(dir, "child1.pid")
		pid2File := filepath.Join(dir, "child2.pid")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rawGuard, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		g := rawGuard.(*unixGuard)

		script := fmt.Sprintf("sleep 30 & echo $! > %s; sleep 30 & echo $! > %s; exit 0",
			strconv.Quote(pid1File), strconv.Quote(pid2File))
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		g.configure(cmd)
		testutil.FailErr(t, "start leader", cmd.Start())
		testutil.FailErr(t, "onStarted", g.onStarted(cmd))

		child1 := waitForPIDFile(t, pid1File)
		child2 := waitForPIDFile(t, pid2File)
		t.Cleanup(func() {
			_ = syscall.Kill(child1, syscall.SIGKILL)
			_ = syscall.Kill(child2, syscall.SIGKILL)
		})

		untracked := false
		g.untrack = func() { untracked = true }
		g.ops.stopPoll = func(time.Duration) {}
		var attempts atomic.Int32
		g.ops.sessionMembersChecked = func(sid int) ([]int, osprocess.SessionListingStatus) {
			if attempts.Add(1) <= reapedStopMaxPasses {
				return []int{child1}, osprocess.SessionListingIncomplete
			}
			return osprocess.SessionMembersChecked(sid)
		}

		testutil.FailErr(t, "guard wait", g.wait(cmd))
		if !g.unresolved {
			t.Fatal("persistent partial listing before reap did not mark guard unresolved")
		}

		g.kill(cmd)
		g.release()
		waitForProcessGone(t, child1)
		waitForProcessGone(t, child2)
		if untracked {
			t.Fatal("release untracked session despite persistent pre-reap incomplete discovery")
		}
	})

	t.Run("transient uncertain inspection before reap retries and kills child", func(t *testing.T) {
		dir := t.TempDir()
		pidFile := filepath.Join(dir, "child.pid")

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rawGuard, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		g := rawGuard.(*unixGuard)

		script := fmt.Sprintf("sleep 30 & echo $! > %s; exit 0", strconv.Quote(pidFile))
		cmd := exec.CommandContext(ctx, "sh", "-c", script)
		g.configure(cmd)
		testutil.FailErr(t, "start leader", cmd.Start())
		testutil.FailErr(t, "onStarted", g.onStarted(cmd))

		childPID := waitForPIDFile(t, pidFile)
		t.Cleanup(func() { _ = syscall.Kill(childPID, syscall.SIGKILL) })

		untracked := false
		g.untrack = func() { untracked = true }
		var inspections atomic.Int32
		g.ops.inspectSessionMember = func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
			if pid == childPID && inspections.Add(1) == 1 {
				return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
			}
			return osprocess.InspectSessionMember(pid, sid)
		}

		testutil.FailErr(t, "guard wait", g.wait(cmd))
		if g.unresolved {
			t.Fatal("transient uncertain inspection before reap remained unresolved after retry")
		}

		g.kill(cmd)
		g.release()
		waitForProcessGone(t, childPID)
		if !untracked {
			t.Fatal("release did not untrack after transient uncertain inspection recovered")
		}
	})
}

// TestSweepReapedSessionTransientListingFailureRetriesAndKillsOmittedChild
// verifies that a transient SessionListingFailed during post-reap sweep retries
// while a witness stays alive, discovers and kills an omitted child, and settles
// without remaining unresolved.
func TestSweepReapedSessionTransientListingFailureRetriesAndKillsOmittedChild(t *testing.T) {
	leader := osprocess.Incarnation{PID: 880, Start: 10}
	witness := osprocess.Incarnation{PID: 881, Start: 881}
	omitted := osprocess.Incarnation{PID: 882, Start: 882}
	stopped := map[osprocess.Incarnation]bool{witness: true}
	killed := map[osprocess.Incarnation]bool{}
	scans := 0
	untracked := false
	now := time.Unix(1_700_000_000, 0)

	g := &unixGuard{
		leader:     leader,
		reaped:     true,
		terminated: true,
		snapshot:   []osprocess.Incarnation{witness},
		untrack:    func() { untracked = true },
		ops: guardOps{
			now:              func() time.Time { return now },
			stopPoll:         func(d time.Duration) { now = now.Add(d) },
			incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == witness || inc == omitted },
			incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
				if stopped[inc] {
					return osprocess.StateStopped
				}
				return osprocess.StateRunning
			},
			sessionMembersChecked: func(int) ([]int, osprocess.SessionListingStatus) {
				scans++
				if scans == 1 {
					return nil, osprocess.SessionListingFailed
				}
				return []int{witness.PID, omitted.PID}, osprocess.SessionListingComplete
			},
			inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
				if sid != leader.PID {
					return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
				}
				switch pid {
				case witness.PID:
					return witness, osprocess.SessionMemberVerified
				case omitted.PID:
					return omitted, osprocess.SessionMemberVerified
				default:
					return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
				}
			},
			signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
				switch sig {
				case syscall.SIGSTOP:
					stopped[inc] = true
				case syscall.SIGKILL:
					killed[inc] = true
				default:
				}
				return nil
			},
		},
	}

	g.kill(nil)
	if g.unresolved {
		t.Fatal("transient listing failure during sweep remained unresolved after retry settled")
	}
	if !killed[omitted] || !slices.Contains(g.snapshot, omitted) {
		t.Fatalf("omitted child missed after transient sweep listing failure: snapshot=%+v killed=%+v", g.snapshot, killed)
	}
	g.release()
	if !untracked {
		t.Fatal("release did not untrack after transient sweep listing failure recovered")
	}
}

// TestBindingAndSignalPathsProtectReusedPIDOutsideSession verifies session and
// incarnation agreement at both binding and signal delivery across every path:
// snapshotBeforeReap, scanSessionLocked/signalLocked, scanReaperSession, and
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
		g.ops.sessionMembersChecked = func(int) ([]int, osprocess.SessionListingStatus) {
			return []int{bystander.Process.Pid}, osprocess.SessionListingComplete
		}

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

		g.ops.sessionMembersChecked = func(int) ([]int, osprocess.SessionListingStatus) {
			return []int{bystander.Process.Pid}, osprocess.SessionListingComplete
		}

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

	t.Run("scanReaperSession and reapWithOps reject reused PID outside session", func(t *testing.T) {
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
		ops.sessionMembers = func(int) []int {
			return []int{bystander.Process.Pid}
		}

		discovered := scanReaperSession(leaderInc.PID, leaderInc, ops)
		if slices.Contains(discovered, bystanderInc) {
			t.Fatalf("scanReaperSession bound reused PID outside session: %+v", discovered)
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
		g.ops.sessionMembersChecked = func(int) ([]int, osprocess.SessionListingStatus) {
			return nil, osprocess.SessionListingComplete
		}

		g.kill(cmd)
		if !bystanderInc.Alive() {
			t.Fatalf("guard killed bystander (pid=%d) outside session %d despite matching incarnation",
				bystander.Process.Pid, g.leader.PID)
		}
	})
}
