//go:build unix

package exec

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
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
		if !g.mu.TryLock() {
			t.Error("guard lock held during stopPoll")
		} else {
			g.mu.Unlock()
		}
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
	g.ops.inspectSessionMember = func(pid, _ int) (osprocess.Incarnation, osprocess.SessionInspection) {
		switch pid {
		case member.Process.Pid:
			return memberInc, osprocess.SessionMemberVerified
		case child.Process.Pid:
			return childInc, osprocess.SessionMemberVerified
		default:
			return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
		}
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

func TestSweepReapedSessionSignalFailuresPreserveTrackingAndUnstrandStopped(t *testing.T) {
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
}

func TestSweepReapedSessionPassExhaustionAndMidScanWitnessRetry(t *testing.T) {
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
					default:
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

	t.Run("mid-scan witness loss retries with surviving witness and kills third member", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 600, Start: 10}
		m1 := osprocess.Incarnation{PID: 601, Start: 601}
		m2 := osprocess.Incarnation{PID: 602, Start: 602}
		m3 := osprocess.Incarnation{PID: 603, Start: 603}
		m1Alive := true
		stopped := map[osprocess.Incarnation]bool{m1: true, m2: true}
		killed := map[osprocess.Incarnation]bool{}
		scans := 0
		now := time.Unix(1_700_000_000, 0)
		ops := guardOps{
			now:      func() time.Time { return now },
			stopPoll: func(d time.Duration) { now = now.Add(d) },
			incarnationAlive: func(inc osprocess.Incarnation) bool {
				if inc == m1 {
					return m1Alive
				}
				return inc == m2 || inc == m3
			},
			incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
				if inc == m1 && !m1Alive {
					return osprocess.StateExited
				}
				if stopped[inc] {
					return osprocess.StateStopped
				}
				return osprocess.StateRunning
			},
			incarnationInSession: func(inc osprocess.Incarnation, sid int) bool {
				return sid == leader.PID && (inc == m1 || inc == m2 || inc == m3)
			},
			sessionMembers: func(int) []int {
				scans++
				if scans == 1 {
					// First witness disappears during enumeration while returning m3.
					m1Alive = false
					return []int{m1.PID, m2.PID, m3.PID}
				}
				return []int{m2.PID, m3.PID}
			},
			incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
				switch pid {
				case m1.PID:
					return m1, m1Alive
				case m2.PID:
					return m2, true
				case m3.PID:
					return m3, true
				default:
					return osprocess.Incarnation{}, false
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
		}

		updated, unresolved := sweepReapedSession(leader, []osprocess.Incarnation{m1, m2}, ops)
		if unresolved {
			t.Fatal("surviving-witness retry reported unresolved")
		}
		if scans < 3 {
			t.Fatalf("scans = %d, want retry after invalid scan plus settled rescan", scans)
		}
		if !killed[m3] || !slices.Contains(updated, m3) {
			t.Fatalf("third member m3 missed after mid-scan witness loss: updated=%+v killed=%+v", updated, killed)
		}
	})
}

func TestSweepReapedSessionListingFailureAndReplacementFiltering(t *testing.T) {
	t.Run("failed process listing marks unresolved and preserves reaper tracking", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 650, Start: 10}
		member := osprocess.Incarnation{PID: 651, Start: 651}
		untracked := false
		now := time.Unix(1_700_000_000, 0)
		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{member},
			untrack:    func() { untracked = true },
			ops: guardOps{
				now:                   func() time.Time { return now },
				stopPoll:              func(d time.Duration) { now = now.Add(d) },
				incarnationAlive:      func(inc osprocess.Incarnation) bool { return inc == member },
				incarnationState:      func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateStopped },
				sessionMembersChecked: func(int) ([]int, osprocess.SessionListingStatus) {
					return nil, osprocess.SessionListingFailed
				},
				incarnationOf:         func(pid int) (osprocess.Incarnation, bool) { return member, pid == member.PID },
				signalProcess:         func(osprocess.Incarnation, syscall.Signal) error { return nil },
			},
		}

		g.kill(nil)
		if !g.unresolved {
			t.Fatal("failed process listing did not mark guard unresolved")
		}
		g.release()
		if untracked {
			t.Fatal("release untracked session after process listing failure")
		}
	})

	t.Run("replacement PID outside session is never added or signaled", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 700, Start: 10}
		member := osprocess.Incarnation{PID: 701, Start: 701}
		replacement := osprocess.Incarnation{PID: 702, Start: 9999}
		signaled := map[osprocess.Incarnation]bool{}
		now := time.Unix(1_700_000_000, 0)
		ops := guardOps{
			now:              func() time.Time { return now },
			stopPoll:         func(d time.Duration) { now = now.Add(d) },
			incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == member },
			incarnationState: func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateStopped },
			incarnationInSession: func(inc osprocess.Incarnation, sid int) bool {
				return sid == leader.PID && inc == member
			},
			sessionMembers: func(int) []int { return []int{member.PID, replacement.PID} },
			incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
				if pid == replacement.PID {
					return replacement, true
				}
				return member, pid == member.PID
			},
			signalProcess: func(inc osprocess.Incarnation, _ syscall.Signal) error {
				signaled[inc] = true
				return nil
			},
		}

		updated, unresolved := sweepReapedSession(leader, []osprocess.Incarnation{member}, ops)
		if unresolved {
			t.Fatal("replacement filtering reported unresolved")
		}
		if signaled[replacement] || slices.Contains(updated, replacement) {
			t.Fatalf("replacement PID outside session was signaled or retained: updated=%+v signaled=%+v", updated, signaled)
		}
	})
}

func TestSweepReapedSessionTransientIncompleteEnumerationRecovers(t *testing.T) {
	leader := osprocess.Incarnation{PID: 780, Start: 10}
	witness := osprocess.Incarnation{PID: 781, Start: 781}
	omitted := osprocess.Incarnation{PID: 782, Start: 782}
	unrelated := osprocess.Incarnation{PID: 789, Start: 789}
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
					return []int{witness.PID}, osprocess.SessionListingIncomplete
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
		t.Fatal("transient incomplete enumeration remained unresolved after retry settled")
	}
	if !killed[omitted] || !slices.Contains(g.snapshot, omitted) {
		t.Fatalf("omitted child missed after transient incomplete enumeration: snapshot=%+v killed=%+v", g.snapshot, killed)
	}
	if killed[unrelated] {
		t.Fatal("unrelated process was signaled")
	}
	g.release()
	if !untracked {
		t.Fatal("release did not untrack after transient incomplete enumeration settled")
	}
}

func TestSweepReapedSessionPersistentIncompleteEnumerationPreservesTracking(t *testing.T) {
	leader := osprocess.Incarnation{PID: 790, Start: 10}
	witness := osprocess.Incarnation{PID: 791, Start: 791}
	verified := osprocess.Incarnation{PID: 792, Start: 792}
	unrelated := osprocess.Incarnation{PID: 799, Start: 799}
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
			incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == witness || inc == verified },
			incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
				if stopped[inc] {
					return osprocess.StateStopped
				}
				return osprocess.StateRunning
			},
			sessionMembersChecked: func(int) ([]int, osprocess.SessionListingStatus) {
				scans++
				return []int{witness.PID, verified.PID}, osprocess.SessionListingIncomplete
			},
			inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
				if sid != leader.PID {
					return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
				}
				switch pid {
				case witness.PID:
					return witness, osprocess.SessionMemberVerified
				case verified.PID:
					return verified, osprocess.SessionMemberVerified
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
	if !g.unresolved {
		t.Fatal("persistent incomplete enumeration did not mark guard unresolved")
	}
	if scans != reapedStopMaxPasses {
		t.Fatalf("scans = %d, want %d bounded retries", scans, reapedStopMaxPasses)
	}
	if !killed[verified] || !slices.Contains(g.snapshot, verified) {
		t.Fatalf("verified discovery was dropped during incomplete enumeration: snapshot=%+v killed=%+v", g.snapshot, killed)
	}
	if killed[unrelated] {
		t.Fatal("unrelated process was signaled")
	}
	g.release()
	if untracked {
		t.Fatal("release untracked session despite persistent incomplete enumeration")
	}
}

func TestSweepReapedSessionUncertainInspection(t *testing.T) {
	t.Run("transient uncertain inspection retries then stops kills and settles", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 750, Start: 10}
		member := osprocess.Incarnation{PID: 751, Start: 751}
		late := osprocess.Incarnation{PID: 752, Start: 752}
		stopped := map[osprocess.Incarnation]bool{member: true}
		killed := map[osprocess.Incarnation]bool{}
		lateInspections := 0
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
				incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == member || inc == late },
				incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
					if stopped[inc] {
						return osprocess.StateStopped
					}
					return osprocess.StateRunning
				},
				sessionMembers: func(int) []int { return []int{member.PID, late.PID} },
				inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
					if sid != leader.PID {
						return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
					}
					switch pid {
					case member.PID:
						return member, osprocess.SessionMemberVerified
					case late.PID:
						lateInspections++
						if lateInspections == 1 {
							return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
						}
						return late, osprocess.SessionMemberVerified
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
			t.Fatal("transient uncertain inspection stayed unresolved after retry settled")
		}
		if !killed[late] || !slices.Contains(g.snapshot, late) {
			t.Fatalf("late member missed after transient uncertain inspection: snapshot=%+v killed=%+v", g.snapshot, killed)
		}
		g.release()
		if !untracked {
			t.Fatal("release did not untrack after transient uncertain inspection settled")
		}
	})

	t.Run("persistent uncertain inspection preserves tracking and never signals unverified PID", func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 760, Start: 10}
		member := osprocess.Incarnation{PID: 761, Start: 761}
		const unverifiedPID = 762
		signaledPIDs := map[int]bool{}
		scans := 0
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
				incarnationState: func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateStopped },
				sessionMembers: func(int) []int {
					scans++
					return []int{member.PID, unverifiedPID}
				},
				inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
					if sid == leader.PID && pid == member.PID {
						return member, osprocess.SessionMemberVerified
					}
					if pid == unverifiedPID {
						return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
					}
					return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
				},
				signalProcess: func(inc osprocess.Incarnation, _ syscall.Signal) error {
					signaledPIDs[inc.PID] = true
					return nil
				},
			},
		}

		g.kill(nil)
		if !g.unresolved {
			t.Fatal("persistent uncertain inspection did not mark guard unresolved")
		}
		if scans != reapedStopMaxPasses {
			t.Fatalf("scans = %d, want %d retries before exhaustion", scans, reapedStopMaxPasses)
		}
		if signaledPIDs[unverifiedPID] {
			t.Fatalf("unverified PID %d was signaled", unverifiedPID)
		}
		for _, inc := range g.snapshot {
			if inc.PID == unverifiedPID {
				t.Fatalf("unverified PID %d was added to snapshot: %+v", unverifiedPID, g.snapshot)
			}
		}
		g.release()
		if untracked {
			t.Fatal("release untracked session despite persistent uncertain inspection")
		}
	})
}

func TestSweepReapedSessionKillFirstBlocksReleaseUntilPublished(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 800, Start: 10}
		m1 := osprocess.Incarnation{PID: 801, Start: 801}
		m2 := osprocess.Incarnation{PID: 802, Start: 802}
		sweepEntered := make(chan struct{})
		releaseSweep := make(chan struct{})
		var scans atomic.Int32
		var untracked atomic.Bool
		var releaseReturned atomic.Bool
		var postReleaseSignals atomic.Int32
		var m2Signals []syscall.Signal
		now := time.Unix(1_700_000_000, 0)

		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{m1},
			untrack:    func() { untracked.Store(true) },
			ops: guardOps{
				now:              func() time.Time { return now },
				stopPoll:         func(d time.Duration) { now = now.Add(d) },
				incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == m1 || inc == m2 },
				incarnationState: func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateStopped },
				inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
					if sid != leader.PID {
						return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
					}
					switch pid {
					case m1.PID:
						return m1, osprocess.SessionMemberVerified
					case m2.PID:
						return m2, osprocess.SessionMemberVerified
					default:
						return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
					}
				},
				sessionMembers: func(int) []int {
					if scans.Add(1) == 1 {
						close(sweepEntered)
						<-releaseSweep
					}
					return []int{m1.PID, m2.PID}
				},
				signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
					if releaseReturned.Load() {
						postReleaseSignals.Add(1)
					}
					if inc == m2 {
						m2Signals = append(m2Signals, sig)
						if sig == syscall.SIGKILL {
							return syscall.EPERM
						}
					}
					return nil
				},
			},
		}

		killDone := make(chan struct{})
		go func() {
			defer close(killDone)
			g.kill(nil)
		}()
		<-sweepEntered

		// Guard mutex must not be held while kill's sweep is blocked.
		if !g.mu.TryLock() {
			t.Fatal("guard lock held while kill sweep was blocked")
		}
		g.mu.Unlock()

		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			g.release()
			releaseReturned.Store(true)
		}()

		// Wait until release is durably blocked on the in-flight sweep channel.
		synctest.Wait()
		select {
		case <-releaseDone:
			t.Fatal("release completed before overlapping kill sweep published results")
		default:
		}
		if untracked.Load() {
			t.Fatal("release untracked while kill sweep was still in flight")
		}

		close(releaseSweep)
		<-killDone
		<-releaseDone

		if !g.unresolved {
			t.Fatal("overlapping kill error was lost")
		}
		if untracked.Load() {
			t.Fatal("release untracked despite error published by overlapping kill sweep")
		}
		if !slices.Contains(g.snapshot, m2) || !slices.Contains(m2Signals, syscall.SIGKILL) {
			t.Fatalf("discovered m2 was not published and signaled: snapshot=%+v m2Signals=%v", g.snapshot, m2Signals)
		}
		if scans.Load() != 2 {
			t.Fatalf("scans = %d, want 2 (single sweep without redundant release sweep)", scans.Load())
		}
		if postReleaseSignals.Load() != 0 {
			t.Fatalf("post-release signals = %d, want 0", postReleaseSignals.Load())
		}
	})
}

func TestSweepReapedSessionReleaseClosesAdmissionAgainstDelayedKill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		leader := osprocess.Incarnation{PID: 810, Start: 10}
		m1 := osprocess.Incarnation{PID: 811, Start: 811}
		m2 := osprocess.Incarnation{PID: 812, Start: 812}
		sweepEntered := make(chan struct{})
		releaseSweep := make(chan struct{})
		var scans atomic.Int32
		var totalSignals atomic.Int32
		var postReleaseSignals atomic.Int32
		var releaseReturned atomic.Bool
		var untracked atomic.Bool
		var m2Signals []syscall.Signal
		now := time.Unix(1_700_000_000, 0)

		g := &unixGuard{
			leader:     leader,
			reaped:     true,
			terminated: true,
			snapshot:   []osprocess.Incarnation{m1},
			untrack:    func() { untracked.Store(true) },
			ops: guardOps{
				now:              func() time.Time { return now },
				stopPoll:         func(d time.Duration) { now = now.Add(d) },
				incarnationAlive: func(inc osprocess.Incarnation) bool { return inc == m1 || inc == m2 },
				incarnationState: func(osprocess.Incarnation) osprocess.ProcessState { return osprocess.StateStopped },
				inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
					if sid != leader.PID {
						return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
					}
					switch pid {
					case m1.PID:
						return m1, osprocess.SessionMemberVerified
					case m2.PID:
						return m2, osprocess.SessionMemberVerified
					default:
						return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
					}
				},
				sessionMembers: func(int) []int {
					if scans.Add(1) == 1 {
						close(sweepEntered)
						<-releaseSweep
					}
					return []int{m1.PID, m2.PID}
				},
				signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
					totalSignals.Add(1)
					if releaseReturned.Load() {
						postReleaseSignals.Add(1)
					}
					if inc == m2 {
						m2Signals = append(m2Signals, sig)
					}
					return nil
				},
			},
		}

		releaseDone := make(chan struct{})
		go func() {
			defer close(releaseDone)
			g.release()
			releaseReturned.Store(true)
		}()
		<-sweepEntered

		// Guard mutex must not be held while release's sweep is blocked.
		if !g.mu.TryLock() {
			t.Fatal("guard lock held while release sweep was blocked")
		}
		g.mu.Unlock()

		// Delayed kill callback arrives while release owns the sweep.
		killDone := make(chan struct{})
		go func() {
			defer close(killDone)
			g.kill(nil)
		}()

		// Wait until delayed kill is durably blocked joining release's sweep.
		synctest.Wait()
		select {
		case <-killDone:
			t.Fatal("delayed kill returned before release sweep completed")
		default:
		}
		if untracked.Load() {
			t.Fatal("release untracked while sweep was still in flight")
		}

		close(releaseSweep)
		<-releaseDone
		<-killDone

		if !untracked.Load() {
			t.Fatal("clean release sweep did not untrack session")
		}
		if g.unresolved {
			t.Fatal("clean release sweep reported unresolved")
		}
		if !slices.Contains(g.snapshot, m2) || !slices.Contains(m2Signals, syscall.SIGKILL) {
			t.Fatalf("discovered m2 was not published and signaled: snapshot=%+v m2Signals=%v", g.snapshot, m2Signals)
		}
		if scans.Load() != 2 {
			t.Fatalf("scans = %d, want 2 (overlapping kill must not start a second sweep)", scans.Load())
		}

		// A delayed timer callback arriving after release has completed must do nothing.
		scansAfterRelease := scans.Load()
		signalsAfterRelease := totalSignals.Load()
		g.kill(nil)
		if scans.Load() != scansAfterRelease || totalSignals.Load() != signalsAfterRelease {
			t.Fatalf("post-release kill ran work: scans %d->%d signals %d->%d",
				scansAfterRelease, scans.Load(), signalsAfterRelease, totalSignals.Load())
		}
		if postReleaseSignals.Load() != 0 {
			t.Fatalf("post-release signals = %d, want 0", postReleaseSignals.Load())
		}
	})
}
