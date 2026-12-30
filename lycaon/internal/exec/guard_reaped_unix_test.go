//go:build unix

package exec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

const always = 1 << 30

// fakeProcess is one row of a fakeProcessTable.
type fakeProcess struct {
	inc   osprocess.Incarnation
	sid   int
	state osprocess.ProcessState
	// stopAfter polls pass between SIGSTOP and the stopped state.
	stopAfter int
	stopping  bool
	// onStop runs when the process stops.
	onStop  func()
	refuses map[syscall.Signal]error
	// uncertain inspections pass before the process can be identified.
	uncertain int
	signals   []syscall.Signal
}

// fakeProcessTable is a host whose processes react to signals and whose
// listings fail as a scenario says. It never decides what cleanup should do.
type fakeProcessTable struct {
	mu    sync.Mutex
	now   time.Time
	procs []*fakeProcess
	scans int
	// onList runs at the start of each scan, outside mu.
	onList func(scan int)
	// failures scans end with failWith; an incomplete one misses the last member.
	failures int
	failWith osprocess.SessionListingStatus
	// stray PIDs are listed although they left the session.
	stray []int
}

func (f *fakeProcessTable) add(pid, sid int) *fakeProcess {
	p := &fakeProcess{inc: osprocess.Incarnation{PID: pid, Start: int64(pid)}, sid: sid, state: osprocess.StateRunning}
	f.procs = append(f.procs, p)
	return p
}

func (f *fakeProcessTable) live(pid int) *fakeProcess {
	for _, p := range f.procs {
		if p.inc.PID == pid && p.state != osprocess.StateExited {
			return p
		}
	}
	return nil
}

func (f *fakeProcessTable) signal(inc osprocess.Incarnation, sig syscall.Signal) error {
	p := f.live(inc.PID)
	if p == nil || p.inc != inc {
		return syscall.ESRCH
	}
	p.signals = append(p.signals, sig)
	if err := p.refuses[sig]; err != nil {
		return err
	}
	switch sig {
	case syscall.SIGSTOP:
		p.stopping = true
		p.settleStop()
	case syscall.SIGCONT:
		p.state = osprocess.StateRunning
	case syscall.SIGKILL:
		p.state = osprocess.StateExited
	default:
	}
	return nil
}

func (p *fakeProcess) settleStop() {
	if !p.stopping || p.stopAfter > 0 {
		return
	}
	p.stopping = false
	p.state = osprocess.StateStopped
	if p.onStop != nil {
		p.onStop()
	}
}

func (f *fakeProcessTable) ops() guardOps {
	return guardOps{
		processTable: processTable{
			sessionMembers: func(sid int) ([]int, osprocess.SessionListingStatus) {
				f.mu.Lock()
				f.scans++
				scan := f.scans
				f.mu.Unlock()
				if f.onList != nil {
					f.onList(scan)
				}
				f.mu.Lock()
				defer f.mu.Unlock()
				if scan <= f.failures && f.failWith == osprocess.SessionListingFailed {
					return nil, f.failWith
				}
				pids := slices.Clone(f.stray)
				for _, p := range f.procs {
					if p.sid == sid && p.state != osprocess.StateExited {
						pids = append(pids, p.inc.PID)
					}
				}
				if scan <= f.failures {
					return pids[:max(0, len(pids)-1)], f.failWith
				}
				return pids, osprocess.SessionListingComplete
			},
			incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if p := f.live(pid); p != nil {
					return p.inc, true
				}
				return osprocess.Incarnation{}, false
			},
			incarnationAlive: func(inc osprocess.Incarnation) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				p := f.live(inc.PID)
				return p != nil && p.inc == inc
			},
			inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
				f.mu.Lock()
				defer f.mu.Unlock()
				p := f.live(pid)
				if p == nil || p.sid != sid {
					return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
				}
				if p.uncertain > 0 {
					p.uncertain--
					return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
				}
				return p.inc, osprocess.SessionMemberVerified
			},
			signalProcess: func(inc osprocess.Incarnation, sig syscall.Signal) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.signal(inc, sig)
			},
			signalGroup: func(inc osprocess.Incarnation, sig syscall.Signal) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.signal(inc, sig)
			},
		},
		incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
			f.mu.Lock()
			defer f.mu.Unlock()
			if p := f.live(inc.PID); p != nil && p.inc == inc {
				return p.state
			}
			return osprocess.StateExited
		},
		now: func() time.Time {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.now
		},
		stopPoll: func(d time.Duration) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.now = f.now.Add(d)
			for _, p := range slices.Clone(f.procs) {
				if p.stopping {
					p.stopAfter--
					p.settleStop()
				}
			}
		},
	}
}

const (
	fakeSession  = 100
	otherSession = 900
)

// newFakeGuard is a terminated guard whose session leader is pid fakeSession.
func newFakeGuard(table *fakeProcessTable) (g *unixGuard, untracked func() bool) {
	table.now = time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	done := false
	g = &unixGuard{
		leader:     osprocess.Incarnation{PID: fakeSession, Start: fakeSession},
		terminated: true,
		ops:        table.ops(),
		untrack: func() {
			mu.Lock()
			defer mu.Unlock()
			done = true
		},
	}
	return g, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return done
	}
}

// requireCleaned checks what every cleanup promises, whatever went wrong.
func requireCleaned(t *testing.T, table *fakeProcessTable, spared []*fakeProcess, resolved, untracked bool) {
	t.Helper()
	if untracked != resolved {
		t.Errorf("untracked = %t want %t: only a finished cleanup releases the session", untracked, resolved)
	}
	for _, p := range table.procs {
		if slices.Contains(spared, p) {
			if len(p.signals) != 0 {
				t.Errorf("process %d is not a verified member but got %v", p.inc.PID, p.signals)
			}
			continue
		}
		if p.state == osprocess.StateStopped {
			t.Errorf("process %d was left stopped after %v", p.inc.PID, p.signals)
		}
		if p.state != osprocess.StateExited && p.refuses[syscall.SIGKILL] == nil {
			t.Errorf("member %d survived with %v", p.inc.PID, p.signals)
		}
		if resolved && slices.Index(p.signals, syscall.SIGKILL) == 0 {
			t.Errorf("member %d was killed before it was stopped, so it could still fork", p.inc.PID)
		}
	}
}

func TestSweepOfAReapedSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		// arrange changes the table around one known member and returns the
		// processes that must get no signal.
		arrange    func(table *fakeProcessTable, member *fakeProcess) (spared []*fakeProcess)
		unresolved bool
		wantScans  func(int) bool
	}{
		{name: "nothing goes wrong", arrange: func(*fakeProcessTable, *fakeProcess) []*fakeProcess { return nil }},
		{name: "a member forks until it is seen stopped", arrange: func(table *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.stopAfter = 3
			member.onStop = func() { table.add(102, fakeSession) }
			return nil
		}},
		{name: "the last member ends and its session ID is reused", arrange: func(table *fakeProcessTable, member *fakeProcess) (spared []*fakeProcess) {
			reused := &fakeProcess{inc: osprocess.Incarnation{PID: 300, Start: 300}, sid: fakeSession, state: osprocess.StateRunning}
			member.onStop = func() {
				member.state = osprocess.StateExited
				table.procs = append(table.procs, reused)
			}
			return []*fakeProcess{reused}
		}, wantScans: func(scans int) bool { return scans == 0 }},
		{name: "a member refuses to be killed", arrange: func(_ *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.refuses = map[syscall.Signal]error{syscall.SIGKILL: syscall.EPERM}
			return nil
		}, unresolved: true},
		{name: "a member refuses to stop", arrange: func(_ *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.refuses = map[syscall.Signal]error{syscall.SIGSTOP: syscall.EPERM}
			return nil
		}, unresolved: true},
		{name: "a member is never seen stopped", arrange: func(_ *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.stopAfter = always
			return nil
		}, unresolved: true},
		{name: "every scan finds a new member", arrange: func(table *fakeProcessTable, _ *fakeProcess) []*fakeProcess {
			table.onList = func(scan int) { table.add(200+scan, fakeSession) }
			return nil
		}, unresolved: true, wantScans: func(scans int) bool { return scans == reapedStopMaxPasses }},
		{name: "the witness ends during a scan while another member lives", arrange: func(table *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			table.add(102, fakeSession)
			table.onList = func(scan int) {
				if scan == 2 {
					member.state = osprocess.StateExited
					table.add(103, fakeSession)
				}
			}
			return nil
		}},
		{name: "a listed process left the session", arrange: func(table *fakeProcessTable, _ *fakeProcess) []*fakeProcess {
			table.stray = []int{300}
			return []*fakeProcess{table.add(300, otherSession)}
		}},
		{name: "a known member moved to a new session after listing", arrange: func(_ *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.sid = otherSession
			return nil
		}},
		{name: "a known member's PID was reused", arrange: func(table *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.state = osprocess.StateExited
			reused := &fakeProcess{inc: osprocess.Incarnation{PID: member.inc.PID, Start: 999}, sid: otherSession, state: osprocess.StateRunning}
			table.procs = append(table.procs, reused)
			return []*fakeProcess{reused}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := &fakeProcessTable{}
			member := table.add(101, fakeSession)
			spared := tc.arrange(table, member)
			g, untracked := newFakeGuard(table)
			g.reaped = true
			g.snapshot = []osprocess.Incarnation{member.inc}
			g.kill(nil)
			g.release()
			if g.unresolved != tc.unresolved {
				t.Errorf("unresolved = %t want %t", g.unresolved, tc.unresolved)
			}
			requireCleaned(t, table, spared, !tc.unresolved, untracked())
			if tc.wantScans != nil && !tc.wantScans(table.scans) {
				t.Errorf("scans = %d", table.scans)
			}
		})
	}
}

// A process table that cannot be read is read again, and a session that stays
// unreadable stays tracked. The rule holds before and after the leader is reaped.
func TestUnreadableProcessTableIsRetriedAndKeepsTheSessionTracked(t *testing.T) {
	faults := []struct {
		name  string
		apply func(table *fakeProcessTable, late *fakeProcess, times int)
	}{
		{"listing fails", func(table *fakeProcessTable, _ *fakeProcess, times int) {
			table.failures, table.failWith = times, osprocess.SessionListingFailed
		}},
		{"listing misses a member", func(table *fakeProcessTable, _ *fakeProcess, times int) {
			table.failures, table.failWith = times, osprocess.SessionListingIncomplete
		}},
		{"a member cannot be identified", func(_ *fakeProcessTable, late *fakeProcess, times int) { late.uncertain = times }},
	}
	for _, reaped := range []bool{false, true} {
		for _, fault := range faults {
			for _, times := range []int{1, always} {
				t.Run(fmt.Sprintf("reaped=%t/%s/%d", reaped, fault.name, times), func(t *testing.T) {
					table := &fakeProcessTable{}
					leader := table.add(fakeSession, fakeSession)
					member, late := table.add(101, fakeSession), table.add(102, fakeSession)
					fault.apply(table, late, times)
					g, untracked := newFakeGuard(table)
					if reaped {
						g.snapshot = []osprocess.Incarnation{member.inc}
					} else {
						g.snapshotBeforeReap()
					}
					leader.state = osprocess.StateExited
					g.reaped = true
					g.kill(nil)
					g.release()

					resolved := times == 1
					if g.unresolved == resolved {
						t.Errorf("unresolved = %t after %d failures", g.unresolved, times)
					}
					var missed []*fakeProcess
					if !resolved {
						missed = append(missed, late)
						if len(g.snapshot) == 0 {
							missed = append(missed, member)
						}
					}
					requireCleaned(t, table, missed, resolved, untracked())
					if table.scans > 2*reapedStopMaxPasses {
						t.Errorf("scans = %d want at most %d for each phase", table.scans, reapedStopMaxPasses)
					}
				})
			}
		}
	}
}

func (f *fakeProcessTable) ended(inc osprocess.Incarnation) bool {
	return f.ops().incarnationState(inc) == osprocess.StateExited
}

// A directory goes only when every process that may use it is accounted for, and
// what was found is killed either way.
func TestReaperKeepsDirectoriesWhileAProcessIsUnaccountedFor(t *testing.T) {
	for name, apply := range map[string]func(table *fakeProcessTable, late *fakeProcess, times int){
		"listing fails": func(table *fakeProcessTable, _ *fakeProcess, times int) {
			table.failures, table.failWith = times, osprocess.SessionListingFailed
		},
		"listing misses a member": func(table *fakeProcessTable, _ *fakeProcess, times int) {
			table.failures, table.failWith = times, osprocess.SessionListingIncomplete
		},
		"a member cannot be identified": func(_ *fakeProcessTable, late *fakeProcess, times int) { late.uncertain = times },
	} {
		for _, times := range []int{0, 1, always} {
			t.Run(fmt.Sprintf("%s/%d", name, times), func(t *testing.T) {
				table := &fakeProcessTable{}
				leader, late := table.add(fakeSession, fakeSession), table.add(101, fakeSession)
				apply(table, late, times)
				scratch := filepath.Join(t.TempDir(), "scratch")
				testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
				ops := table.ops()
				reapWithOps(strings.NewReader(fmt.Sprintf("+g%d\n+d%s\n", fakeSession, scratch)), reaperOps{
					processTable: ops.processTable, stopPoll: ops.stopPoll, ended: table.ended,
					markedProcesses: func(string) ([]osprocess.Incarnation, error) { return nil, nil },
				})
				if leader.state != osprocess.StateExited {
					t.Error("the leader survived")
				}
				accounted := late.state == osprocess.StateExited
				if accounted != (times != always) {
					t.Errorf("member killed = %t after %d failures", accounted, times)
				}
				if _, err := os.Stat(scratch); errors.Is(err, os.ErrNotExist) != accounted {
					t.Errorf("directory stat = %v with every process accounted for = %t", err, accounted)
				}
			})
		}
	}
}

// A leader that ended before the reaper looked leaves nobody to identify its
// session's members by. Only an empty session, or a reused ID, is accounted for.
func TestReaperAsksForTheSessionOfALeaderThatIsGone(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(table *fakeProcessTable)
		removed bool
	}{
		{name: "nobody is left", arrange: func(*fakeProcessTable) {}, removed: true},
		{name: "a member was never handed over", arrange: func(table *fakeProcessTable) { table.add(101, fakeSession) }},
		{name: "the ID belongs to a later process", removed: true, arrange: func(table *fakeProcessTable) {
			table.add(fakeSession, fakeSession).inc.Start = 2 * fakeSession
			table.add(101, fakeSession)
		}},
		{name: "the listing fails once", removed: true, arrange: func(table *fakeProcessTable) {
			table.failures, table.failWith = 1, osprocess.SessionListingFailed
		}},
		{name: "the listing always fails", arrange: func(table *fakeProcessTable) {
			table.failures, table.failWith = always, osprocess.SessionListingFailed
		}},
		{name: "the listing is never complete", arrange: func(table *fakeProcessTable) {
			table.failures, table.failWith = always, osprocess.SessionListingIncomplete
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			table := &fakeProcessTable{}
			tc.arrange(table)
			scratch := filepath.Join(t.TempDir(), "scratch")
			testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
			ops := table.ops()
			reapWithOps(strings.NewReader(fmt.Sprintf("+g%d:%d\n+d%s\n", fakeSession, fakeSession, scratch)), reaperOps{
				processTable: ops.processTable, stopPoll: ops.stopPoll, ended: table.ended,
				markedProcesses: func(string) ([]osprocess.Incarnation, error) { return nil, nil },
			})
			if _, err := os.Stat(scratch); errors.Is(err, os.ErrNotExist) != tc.removed {
				t.Errorf("directory stat = %v want removed = %t", err, tc.removed)
			}
			for _, p := range table.procs {
				if len(p.signals) != 0 {
					t.Errorf("process %d is not a verified member but got %v", p.inc.PID, p.signals)
				}
			}
		})
	}
}

// The rule is the same for a mark whose processes cannot be listed.
func TestReaperKeepsAMarkWhoseProcessesCannotBeListed(t *testing.T) {
	for _, listErr := range []error{nil, syscall.EAGAIN} {
		mark := filepath.Join(t.TempDir(), "mark")
		testutil.FailErr(t, "create mark", os.Mkdir(mark, 0o700))
		for _, name := range []string{"own", "foreign"} {
			testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(mark, name), nil, 0o400))
		}
		reapWithOps(strings.NewReader("+b"+mark+"\n"), reaperOps{
			processTable:    (&fakeProcessTable{}).ops().processTable,
			markedProcesses: func(string) ([]osprocess.Incarnation, error) { return nil, listErr },
		})
		if _, err := os.Stat(mark); errors.Is(err, os.ErrNotExist) != (listErr == nil) {
			t.Errorf("mark stat = %v after listing its processes returned %v", err, listErr)
		}
	}
}

// Kill and release may overlap in either order. One sweeps, the other waits for
// its result, and neither holds the guard's lock meanwhile.
func TestOverlappingKillAndReleaseShareOneSweep(t *testing.T) {
	for _, killFirst := range []bool{true, false} {
		for _, refused := range []bool{true, false} {
			t.Run(fmt.Sprintf("killFirst=%t/refused=%t", killFirst, refused), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					table := &fakeProcessTable{}
					member, late := table.add(101, fakeSession), table.add(102, fakeSession)
					if refused {
						late.refuses = map[syscall.Signal]error{syscall.SIGKILL: syscall.EPERM}
					}
					proceed := make(chan struct{})
					table.onList = func(scan int) {
						if scan == 1 {
							<-proceed
						}
					}
					g, untracked := newFakeGuard(table)
					g.reaped = true
					g.snapshot = []osprocess.Incarnation{member.inc}

					start := func(run func()) chan struct{} {
						done := make(chan struct{})
						go func() { defer close(done); run() }()
						synctest.Wait()
						return done
					}
					kill := func() { g.kill(nil) }
					order := []func(){kill, g.release}
					if !killFirst {
						order = []func(){g.release, kill}
					}
					first, second := start(order[0]), start(order[1])
					select {
					case <-second:
						t.Error("the second call returned while the sweep was running")
					default:
					}
					if !g.mu.TryLock() {
						t.Fatal("the guard's lock is held during the sweep")
					}
					g.mu.Unlock()
					if untracked() {
						t.Error("the session was released while the sweep was running")
					}
					close(proceed)
					<-first
					<-second
					requireCleaned(t, table, nil, !refused, untracked())

					scans, signals := table.scans, len(late.signals)
					if scans != 2 {
						t.Errorf("scans = %d want one sweep of 2", scans)
					}
					g.kill(nil)
					if table.scans != scans || len(late.signals) != signals {
						t.Error("a kill after the release did more work")
					}
				})
			})
		}
	}
}

func TestGuardAndRelaySignalKnownMemberAfterSessionChange(t *testing.T) {
	t.Run("guard snapshot then setsid before kill", func(t *testing.T) {
		table := &fakeProcessTable{}
		leader := table.add(fakeSession, fakeSession)
		member := table.add(101, fakeSession)
		reused := &fakeProcess{inc: osprocess.Incarnation{PID: 102, Start: 999}, sid: otherSession, state: osprocess.StateRunning}
		table.procs = append(table.procs, reused)

		g, untracked := newFakeGuard(table)
		g.snapshotBeforeReap()
		// Member calls setsid after listing; stale entry shares reused's PID with an older start time.
		member.sid = member.inc.PID
		g.snapshot = appendIncarnation(g.snapshot, osprocess.Incarnation{PID: reused.inc.PID, Start: reused.inc.Start - 1})

		leader.state = osprocess.StateExited
		g.reaped = true
		g.kill(nil)
		g.release()

		if g.unresolved {
			t.Fatal("guard left session unresolved after known member moved sessions")
		}
		requireCleaned(t, table, []*fakeProcess{reused}, true, untracked())
	})

	t.Run("supervised relay after member leaves session", func(t *testing.T) {
		table := &fakeProcessTable{}
		table.add(fakeSession, fakeSession)
		member := table.add(101, fakeSession)
		reused := &fakeProcess{inc: osprocess.Incarnation{PID: 102, Start: 999}, sid: otherSession, state: osprocess.StateRunning}
		table.procs = append(table.procs, reused)

		g, _ := newFakeGuard(table)
		g.supervised = true
		baseInspect := g.ops.inspectSessionMember
		g.ops.inspectSessionMember = func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
			inc, status := baseInspect(pid, sid)
			if pid == member.inc.PID && status == osprocess.SessionMemberVerified {
				member.sid = member.inc.PID
			}
			return inc, status
		}

		if !g.relay(nil, syscall.SIGTERM) {
			t.Fatal("relay did not deliver SIGTERM to known member that left the session")
		}
		if !slices.Contains(member.signals, syscall.SIGTERM) {
			t.Fatalf("member signals = %v, want SIGTERM", member.signals)
		}
		if len(reused.signals) != 0 {
			t.Fatalf("unrelated process received %v", reused.signals)
		}
	})
}

func TestReaperEndsKnownMemberAfterSessionChangeBeforeRemovingDirs(t *testing.T) {
	t.Run("discovered member leaves session after listing", func(t *testing.T) {
		table := &fakeProcessTable{}
		leader := table.add(fakeSession, fakeSession)
		member := table.add(101, fakeSession)
		scratch := filepath.Join(t.TempDir(), "scratch")
		testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))

		ops := table.ops()
		baseInspect := ops.inspectSessionMember
		ops.inspectSessionMember = func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
			inc, status := baseInspect(pid, sid)
			if pid == member.inc.PID && status == osprocess.SessionMemberVerified {
				member.sid = member.inc.PID
			}
			return inc, status
		}
		var dirPresentWhileMemberAlive bool
		var exitedAfterKill bool
		baseSignal := ops.signalProcess
		ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
			if inc == member.inc && sig == syscall.SIGKILL {
				member.signals = append(member.signals, sig)
				exitedAfterKill = true
				return nil
			}
			return baseSignal(inc, sig)
		}
		baseAlive := ops.incarnationAlive
		ops.incarnationAlive = func(inc osprocess.Incarnation) bool {
			if inc == member.inc && exitedAfterKill && member.state != osprocess.StateExited {
				if _, err := os.Stat(scratch); err == nil {
					dirPresentWhileMemberAlive = true
				}
				member.state = osprocess.StateExited
				return true
			}
			return baseAlive(inc)
		}

		reapWithOps(strings.NewReader(fmt.Sprintf("+g%d\n+d%s\n", fakeSession, scratch)), reaperOps{
			processTable:    ops.processTable,
			ended:           table.ended,
			stopPoll:        ops.stopPoll,
			markedProcesses: func(string) ([]osprocess.Incarnation, error) { return nil, nil },
		})

		if leader.state != osprocess.StateExited || member.state != osprocess.StateExited {
			t.Fatalf("leader state = %v, member state = %v, want both exited", leader.state, member.state)
		}
		if !dirPresentWhileMemberAlive {
			t.Fatal("directory was not confirmed present while killed member was still draining")
		}
		if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scratch directory stat = %v, want removed after member exited", err)
		}
	})

	t.Run("transferred member in new session ends and reused PID is spared", func(t *testing.T) {
		table := &fakeProcessTable{}
		member := table.add(101, 101)
		reused := &fakeProcess{inc: osprocess.Incarnation{PID: 102, Start: 999}, sid: otherSession, state: osprocess.StateRunning}
		table.procs = append(table.procs, reused)
		scratch := filepath.Join(t.TempDir(), "scratch")
		testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))

		ops := table.ops()
		input := strings.Join([]string{
			fmt.Sprintf("+g%d:%d\n", fakeSession, fakeSession),
			fmt.Sprintf("+m%d:%d:%d\n", fakeSession, member.inc.PID, member.inc.Start),
			fmt.Sprintf("+m%d:%d:%d\n", fakeSession, reused.inc.PID, reused.inc.Start-1),
			fmt.Sprintf("-g%d\n", fakeSession),
			"+d" + scratch + "\n",
		}, "")
		reapWithOps(strings.NewReader(input), reaperOps{
			processTable:    ops.processTable,
			ended:           table.ended,
			stopPoll:        ops.stopPoll,
			markedProcesses: func(string) ([]osprocess.Incarnation, error) { return nil, nil },
		})

		if member.state != osprocess.StateExited {
			t.Fatalf("member state = %v, want exited", member.state)
		}
		if len(reused.signals) != 0 || reused.state != osprocess.StateRunning {
			t.Fatalf("reused PID process got signals %v and state %v, want untouched", reused.signals, reused.state)
		}
		if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("scratch directory stat = %v, want removed", err)
		}
	})
}

func TestReaperAccountsForChildrenStartedDuringShutdown(t *testing.T) {
	for _, proven := range []bool{true, false} {
		t.Run(fmt.Sprintf("exit proven %t", proven), func(t *testing.T) {
			table := &fakeProcessTable{}
			leader := table.add(fakeSession, fakeSession)
			dir := filepath.Join(t.TempDir(), "work")
			testutil.FailErr(t, "create work directory", os.Mkdir(dir, 0o700))
			var late *fakeProcess
			ops := table.ops()
			send := ops.signalProcess
			ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
				if inc == leader.inc && sig == syscall.SIGTERM {
					late = table.add(101, fakeSession)
				}
				return send(inc, sig)
			}
			input := fmt.Sprintf("+g%d\n+p%d\n+d%s\n", fakeSession, fakeSession, dir)
			reapWithOps(strings.NewReader(input), reaperOps{
				processTable: ops.processTable,
				stopPoll:     ops.stopPoll,
				ended: func(inc osprocess.Incarnation) bool {
					return table.ended(inc) && (inc != late.inc || proven)
				},
			})
			if late == nil || late.state != osprocess.StateExited || leader.state != osprocess.StateExited {
				t.Fatalf("unfinished shutdown: leader %+v, child %+v", leader, late)
			}
			if !slices.Equal(leader.signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
				t.Fatalf("overlapping registrations sent %v", leader.signals)
			}
			if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) != proven {
				t.Fatalf("directory after shutdown: %v, exit proven %t", err, proven)
			}
		})
	}
}

func TestReaperSeparatesMovedMemberFromReusedSession(t *testing.T) {
	table := &fakeProcessTable{}
	leader := table.add(fakeSession, fakeSession)
	member := table.add(101, fakeSession)
	var replacement, child *fakeProcess
	ops := table.ops()
	send := ops.signalProcess
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		err := send(inc, sig)
		if inc == leader.inc && sig == syscall.SIGTERM {
			member.sid = member.inc.PID
			leader.state = osprocess.StateExited
			replacement = table.add(fakeSession, fakeSession)
			replacement.inc.Start++
			child = table.add(102, fakeSession)
		}
		return err
	}
	reapWithOps(strings.NewReader(fmt.Sprintf("+g%d\n", fakeSession)), reaperOps{
		processTable: ops.processTable,
		stopPoll:     ops.stopPoll,
		ended:        table.ended,
	})
	if member.state != osprocess.StateExited || child == nil || len(child.signals)+len(replacement.signals) != 0 {
		t.Fatalf("moved member %+v, replacement %+v, unrelated child %+v", member, replacement, child)
	}
}

func TestReaperDrainsMarkedChildStartedDuringEscalation(t *testing.T) {
	table := &fakeProcessTable{}
	parent := table.add(101, fakeSession)
	dir := filepath.Join(t.TempDir(), "mark")
	testutil.FailErr(t, "create mark", os.Mkdir(dir, 0o700))
	var child *fakeProcess
	ops := table.ops()
	send := ops.signalProcess
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if inc == parent.inc && sig == syscall.SIGKILL {
			child = table.add(102, otherSession)
		}
		return send(inc, sig)
	}
	reapWithOps(strings.NewReader("+b"+dir+"\n"), reaperOps{
		processTable: ops.processTable,
		ended:        table.ended,
		markedProcesses: func(string) ([]osprocess.Incarnation, error) {
			if child == nil {
				return []osprocess.Incarnation{parent.inc}, nil
			}
			if child.state != osprocess.StateExited {
				return []osprocess.Incarnation{child.inc}, nil
			}
			return nil, nil
		},
	})
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) || child == nil || !slices.Equal(child.signals, []syscall.Signal{syscall.SIGKILL}) {
		t.Fatalf("mark stat %v, child %+v", err, child)
	}
}

func TestReaperRetainsWorkWhenOnlyAMovedMemberIsKnown(t *testing.T) {
	table := &fakeProcessTable{}
	moved := table.add(101, 101)
	unidentified := table.add(102, fakeSession)
	dir := filepath.Join(t.TempDir(), "work")
	testutil.FailErr(t, "create work directory", os.Mkdir(dir, 0o700))
	input := fmt.Sprintf("+g%d:%d\n+m%d:%d:%d\n-g%d\n+d%s\n",
		fakeSession, fakeSession, fakeSession, moved.inc.PID, moved.inc.Start, fakeSession, dir)
	ops := table.ops()
	reapWithOps(strings.NewReader(input), reaperOps{
		processTable: ops.processTable,
		stopPoll:     ops.stopPoll,
		ended:        table.ended,
	})
	if _, err := os.Stat(dir); err != nil || moved.state != osprocess.StateExited || len(unidentified.signals) != 0 {
		t.Fatalf("work stat %v, moved %+v, unidentified %+v", err, moved, unidentified)
	}
}
