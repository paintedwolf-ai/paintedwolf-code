//go:build unix

package exec

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func assertKilledBySIGKILL(t *testing.T, name string, cmd *exec.Cmd, waited *bool) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		*waited = true
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("%s wait error = %v, want *exec.ExitError(SIGKILL)", name, err)
		}
		ws, ok := exitErr.Sys().(syscall.WaitStatus)
		if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("%s wait status = %v (signal=%v), want SIGKILL", name, ws, ws.Signal())
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		*waited = true
		t.Fatalf("%s did not exit after kill", name)
	}
}

// TestKillAfterReapWaitsForObservedStopBeforeFinalScan distinguishes requesting
// SIGSTOP from observing StateStopped: child only becomes visible once member is
// actually observed stopped (after a poll), so an algorithm that scans right
// after sending SIGSTOP misses child even though SIGSTOP precedes SIGKILL.
func TestKillAfterReapWaitsForObservedStopBeforeFinalScan(t *testing.T) {
	member := exec.Command("sleep", "30")
	testutil.FailErr(t, "start surviving member", member.Start())
	memberWaited := false
	defer func() {
		if !memberWaited {
			_ = member.Process.Kill()
			_ = member.Wait()
		}
	}()
	memberInc, ok := osprocess.IncarnationOf(member.Process.Pid)
	if !ok {
		t.Fatal("failed to read member incarnation")
	}

	child := exec.Command("sleep", "30")
	testutil.FailErr(t, "start late-forked child", child.Start())
	childWaited := false
	defer func() {
		if !childWaited {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	childInc, ok := osprocess.IncarnationOf(child.Process.Pid)
	if !ok {
		t.Fatal("failed to read child incarnation")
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

	stopRequested := false
	stopObserved := false
	now := time.Unix(1_700_000_000, 0)
	g.ops.now = func() time.Time { return now }
	g.ops.stopPoll = func(d time.Duration) {
		// Guard lock must not be held while waiting for stop observation.
		g.mu.Lock()
		g.mu.Unlock()
		now = now.Add(d)
		if stopRequested {
			stopObserved = true
		}
	}
	g.ops.incarnationState = func(inc osprocess.Incarnation) osprocess.ProcessState {
		if inc == memberInc {
			if stopObserved {
				return osprocess.StateStopped
			}
			return osprocess.StateRunning
		}
		return osprocess.StateOf(inc)
	}
	g.ops.sessionMembers = func(int) []int {
		if stopObserved {
			return []int{member.Process.Pid, child.Process.Pid}
		}
		return []int{member.Process.Pid}
	}
	var memberSignals []syscall.Signal
	var childSignals []syscall.Signal
	origSignal := g.ops.signalProcess
	g.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		switch inc {
		case memberInc:
			memberSignals = append(memberSignals, sig)
			if sig == syscall.SIGSTOP {
				stopRequested = true
			}
		case childInc:
			childSignals = append(childSignals, sig)
		}
		return origSignal(inc, sig)
	}

	testutil.FailErr(t, "guard wait", g.wait(cmd))
	g.kill(cmd)

	if !stopObserved {
		t.Fatal("sweep did not wait to observe member StateStopped before scanning")
	}
	if len(memberSignals) < 2 || memberSignals[0] != syscall.SIGSTOP || memberSignals[len(memberSignals)-1] != syscall.SIGKILL {
		t.Fatalf("member signals = %v, want SIGSTOP before SIGKILL", memberSignals)
	}
	if len(childSignals) == 0 || childSignals[len(childSignals)-1] != syscall.SIGKILL {
		t.Fatalf("late-forked child signals = %v, want SIGKILL", childSignals)
	}
	assertKilledBySIGKILL(t, "member", member, &memberWaited)
	assertKilledBySIGKILL(t, "child", child, &childWaited)
}

func TestSweepReapedSessionWitnessLossSkipsScan(t *testing.T) {
	leader := osprocess.Incarnation{PID: 100, Start: 10}
	member := osprocess.Incarnation{PID: 101, Start: 11}
	standIn := osprocess.Incarnation{PID: 202, Start: 99}

	memberAlive := true
	scans := 0
	var signaled []osprocess.Incarnation
	now := time.Unix(1_700_000_000, 0)
	ops := guardOps{
		now:      func() time.Time { return now },
		stopPoll: func(d time.Duration) { now = now.Add(d) },
		incarnationAlive: func(inc osprocess.Incarnation) bool {
			return inc == member && memberAlive
		},
		incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
			if inc == member && memberAlive {
				return osprocess.StateRunning
			}
			return osprocess.StateExited
		},
		sessionMembers: func(int) []int {
			scans++
			return []int{standIn.PID}
		},
		incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
			if pid == standIn.PID {
				return standIn, true
			}
			return osprocess.Incarnation{}, false
		},
		signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
			signaled = append(signaled, inc)
			if inc == member && sig == syscall.SIGSTOP {
				// Member exits on its own before stop can be observed.
				memberAlive = false
			}
			return nil
		},
	}

	_, unresolved := sweepReapedSession(leader, []osprocess.Incarnation{member}, ops)
	if unresolved {
		t.Fatal("exited member without errors reported unresolved")
	}
	if scans != 0 {
		t.Fatalf("sessionMembers scanned %d times after witness loss, want 0", scans)
	}
	if slices.Contains(signaled, standIn) {
		t.Fatal("stand-in process in recycled session was signaled")
	}
}

func TestSweepReapedSessionFailureModesPreserveTrackingAndUnstrandStopped(t *testing.T) {
	t.Run("SIGKILL failure sends SIGCONT and keeps reaper tracking", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 300, Start: 10}
		member := osprocess.Incarnation{PID: 301, Start: 11}
		stopped := false
		var sigs []syscall.Signal
		untracked := false
		now := time.Unix(1_700_000_000, 0)
		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{member},
			untrack:    func() { untracked = true },
			ops: guardOps{
				now:              func() time.Time { return now },
				stopPoll:         func(d time.Duration) { now = now.Add(d) },
				incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == member },
				incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
					if inc == member && stopped {
						return osprocess.StateStopped
					}
					return osprocess.StateRunning
				},
				sessionMembers: func(int) []int { return []int{member.PID} },
				incarnationOf:  func(pid int) (osprocess.Incarnation, bool) { return member, pid == member.PID },
				signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
					sigs = append(sigs, sig)
					if sig == syscall.SIGSTOP {
						stopped = true
						return nil
					}
					if sig == syscall.SIGKILL {
						return syscall.EPERM
					}
					return nil
				},
			},
		}

		g.kill(nil)
		if !g.unresolved {
			t.Fatal("failed SIGKILL did not mark guard unresolved")
		}
		want := []syscall.Signal{syscall.SIGSTOP, syscall.SIGKILL, syscall.SIGCONT}
		if !slices.Equal(sigs, want) {
			t.Fatalf("signals = %v, want %v", sigs, want)
		}
		g.release()
		if untracked {
			t.Fatal("release untracked session with unresolved SIGKILL failure")
		}
	})

	t.Run("SIGSTOP failure marks unresolved and still attempts SIGKILL", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 400, Start: 10}
		member := osprocess.Incarnation{PID: 401, Start: 11}
		var sigs []syscall.Signal
		untracked := false
		now := time.Unix(1_700_000_000, 0)
		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{member},
			untrack:    func() { untracked = true },
			ops: guardOps{
				now:              func() time.Time { return now },
				stopPoll:         func(d time.Duration) { now = now.Add(d) },
				incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == member },
				incarnationState: func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateRunning },
				sessionMembers:   func(int) []int { return []int{member.PID} },
				incarnationOf:    func(pid int) (osprocess.Incarnation, bool) { return member, pid == member.PID },
				signalProcess: func(_ osprocess.Incarnation, sig syscall.Signal) error {
					sigs = append(sigs, sig)
					if sig == syscall.SIGSTOP {
						return syscall.EPERM
					}
					return nil
				},
			},
		}

		g.kill(nil)
		if !g.unresolved {
			t.Fatal("failed SIGSTOP did not mark guard unresolved")
		}
		if !slices.Equal(sigs, []syscall.Signal{syscall.SIGSTOP, syscall.SIGKILL}) {
			t.Fatalf("signals = %v, want [SIGSTOP SIGKILL]", sigs)
		}
		g.release()
		if untracked {
			t.Fatal("release untracked session after SIGSTOP failure")
		}
	})

	t.Run("stop-observation timeout marks unresolved and still delivers SIGKILL", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 450, Start: 10}
		member := osprocess.Incarnation{PID: 451, Start: 451}
		var sigs []syscall.Signal
		untracked := false
		now := time.Unix(1_700_000_000, 0)
		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{member},
			untrack:    func() { untracked = true },
			ops: guardOps{
				now:              func() time.Time { return now },
				stopPoll:         func(d time.Duration) { now = now.Add(d) },
				incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == member },
				incarnationState: func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateRunning },
				sessionMembers:   func(int) []int { return []int{member.PID} },
				incarnationOf:    func(pid int) (osprocess.Incarnation, bool) { return member, pid == member.PID },
				signalProcess: func(_ osprocess.Incarnation, sig syscall.Signal) error {
					sigs = append(sigs, sig)
					return nil
				},
			},
		}

		g.kill(nil)
		if !g.unresolved {
			t.Fatal("stop-observation timeout did not mark guard unresolved")
		}
		if !slices.Equal(sigs, []syscall.Signal{syscall.SIGSTOP, syscall.SIGKILL}) {
			t.Fatalf("signals = %v, want [SIGSTOP SIGKILL]", sigs)
		}
		g.release()
		if untracked {
			t.Fatal("release untracked session after stop-observation timeout")
		}
	})

	t.Run("pass exhaustion on 8th pass marks unresolved and keeps reaper tracking", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 500, Start: 10}
		initial := osprocess.Incarnation{PID: 501, Start: 501}
		nextPID := 502
		pids := []int{initial.PID}
		stopped := map[osprocess.Incarnation]bool{}
		killed := map[osprocess.Incarnation]bool{}
		untracked := false
		now := time.Unix(1_700_000_000, 0)
		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{initial},
			untrack:    func() { untracked = true },
			ops: guardOps{
				now:              func() time.Time { return now },
				stopPoll:         func(d time.Duration) { now = now.Add(d) },
				incarnationAlive: func(osprocess.Incarnation) bool { return true },
				incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
					if stopped[inc] {
						return osprocess.StateStopped
					}
					return osprocess.StateRunning
				},
				sessionMembers: func(int) []int {
					pids = append(pids, nextPID)
					nextPID++
					return append([]int(nil), pids...)
				},
				incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
					return osprocess.Incarnation{PID: pid, Start: int64(pid)}, true
				},
				signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
					switch sig {
					case syscall.SIGSTOP:
						stopped[inc] = true
					case syscall.SIGKILL:
						killed[inc] = true
					}
					return nil
				},
			},
		}

		g.kill(nil)
		if !g.unresolved {
			t.Fatal("pass exhaustion did not mark guard unresolved")
		}
		if len(killed) != 1+reapedStopMaxPasses {
			t.Fatalf("killed %d members, want %d (initial + %d passes)", len(killed), 1+reapedStopMaxPasses, reapedStopMaxPasses)
		}
		g.release()
		if untracked {
			t.Fatal("release untracked session after pass exhaustion")
		}
	})
}
