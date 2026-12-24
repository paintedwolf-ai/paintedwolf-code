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
	// lingers keeps the process running after an accepted SIGKILL.
	lingers bool
	// unreadable hides the start time and the session of a running process.
	unreadable bool
	signals    []syscall.Signal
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
	if p == nil || p.inc != inc || p.unreadable {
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
		if !p.lingers {
			p.state = osprocess.StateExited
		}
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
			pidAlive: func(pid int) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.live(pid) != nil
			},
			incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
				f.mu.Lock()
				defer f.mu.Unlock()
				if p := f.live(pid); p != nil && !p.unreadable {
					return p.inc, true
				}
				return osprocess.Incarnation{}, false
			},
			incarnationAlive: func(inc osprocess.Incarnation) bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				p := f.live(inc.PID)
				return p != nil && p.inc == inc && !p.unreadable
			},
			inspectSessionMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
				f.mu.Lock()
				defer f.mu.Unlock()
				p := f.live(pid)
				if p != nil && p.unreadable {
					return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
				}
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
			signalSessionMember: func(inc osprocess.Incarnation, sid int, sig syscall.Signal) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				p := f.live(inc.PID)
				if p != nil && p.unreadable {
					return syscall.EAGAIN
				}
				if p == nil || p.sid != sid {
					return syscall.ESRCH
				}
				return f.signal(inc, sig)
			},
			signalGroup: func(inc osprocess.Incarnation, sig syscall.Signal) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.signal(inc, sig)
			},
			signalSupervisor: func(inc osprocess.Incarnation, _ bool) error {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.signal(inc, syscall.SIGKILL)
			},
			incarnationState: func(inc osprocess.Incarnation) osprocess.ProcessState {
				f.mu.Lock()
				defer f.mu.Unlock()
				if p := f.live(inc.PID); p != nil && p.unreadable {
					return osprocess.StateUnknown
				} else if p != nil && p.inc == inc {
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
		},
	}
}

// reaperOps is the same host as the companion sees it. The mark holds the
// processes of session markedSession that still run.
func (f *fakeProcessTable) reaperOps() reaperOps {
	return reaperOps{processTable: f.ops().processTable, markedProcesses: func(string) ([]osprocess.Incarnation, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var marked []osprocess.Incarnation
		for _, p := range f.procs {
			if p.sid == markedSession && p.state != osprocess.StateExited {
				marked = append(marked, p.inc)
			}
		}
		return marked, nil
	}}
}

const (
	fakeSession   = 100
	otherSession  = 900
	markedSession = 700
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
		if p.state == osprocess.StateStopped && !p.lingers {
			t.Errorf("process %d was left stopped after %v", p.inc.PID, p.signals)
		}
		if p.state != osprocess.StateExited && !p.lingers && p.refuses[syscall.SIGKILL] == nil {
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
		{name: "a known member left and the session ID is reused", arrange: func(table *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.sid = otherSession
			return []*fakeProcess{member, table.add(300, fakeSession)}
		}, unresolved: true, wantScans: func(scans int) bool { return scans == 0 }},
		{name: "a member outlives its kill", arrange: func(_ *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.lingers = true
			return nil
		}, unresolved: true},
		{name: "a member cannot be read", arrange: func(_ *fakeProcessTable, member *fakeProcess) []*fakeProcess {
			member.unreadable = true
			return []*fakeProcess{member}
		}, unresolved: true},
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
				reapWithOps(strings.NewReader(fmt.Sprintf("+g%d\n+d%s\n", fakeSession, scratch)), table.reaperOps())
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

// Listing a process and signalling it is not enough: a directory goes only when
// each process the companion had to end is seen to have ended.
func TestReaperKeepsDirectoriesUntilEveryProcessHasEnded(t *testing.T) {
	kinds := map[string]struct {
		line     string
		pid, sid int
	}{
		"group leader":           {fmt.Sprintf("+g%d:%d\n", fakeSession, fakeSession), fakeSession, fakeSession},
		"group leader, no start": {fmt.Sprintf("+g%d\n", fakeSession), fakeSession, fakeSession},
		"group member":           {fmt.Sprintf("+g%d:%d\n+m%d:101:101\n", fakeSession, fakeSession, fakeSession), 101, fakeSession},
		"process":                {"+p101:101\n", 101, otherSession},
		"process, no start":      {"+p101\n", 101, otherSession},
		"supervisor":             {"+s101:101\n", 101, otherSession},
		"supervisor, no start":   {"+s101\n", 101, otherSession},
		"marked process":         {"+b/nowhere/mark\n", 101, markedSession},
	}
	faults := map[string]func(*fakeProcess){
		"none":                  func(*fakeProcess) {},
		"refuses the signal":    func(p *fakeProcess) { p.refuses = map[syscall.Signal]error{syscall.SIGKILL: syscall.EPERM} },
		"outlives the signal":   func(p *fakeProcess) { p.lingers = true },
		"cannot be read":        func(p *fakeProcess) { p.unreadable = true },
		"ended before the stop": func(p *fakeProcess) { p.state = osprocess.StateExited },
	}
	for kind, entry := range kinds {
		for fault, apply := range faults {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				table := &fakeProcessTable{}
				target := table.add(entry.pid, entry.sid)
				if entry.pid != fakeSession {
					table.add(fakeSession, fakeSession)
				}
				apply(target)
				scratch := filepath.Join(t.TempDir(), "scratch")
				testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
				reapWithOps(strings.NewReader(entry.line+"+d"+scratch+"\n"), table.reaperOps())
				ended := target.state == osprocess.StateExited
				if _, err := os.Stat(scratch); errors.Is(err, os.ErrNotExist) != ended {
					t.Errorf("directory stat = %v with the process ended = %t", err, ended)
				}
			})
		}
	}
}

// A process that ends by itself took no signal, so what it should have taken
// along may still run.
func TestReaperKeepsDirectoriesAfterAnUndeliveredKill(t *testing.T) {
	for _, kind := range []string{"g", "p", "s"} {
		table := &fakeProcessTable{}
		target := table.add(fakeSession, fakeSession)
		target.refuses = map[syscall.Signal]error{syscall.SIGKILL: syscall.EAGAIN}
		ops := table.reaperOps()
		poll := ops.stopPoll
		ops.stopPoll = func(d time.Duration) {
			poll(d)
			if slices.Contains(target.signals, syscall.SIGKILL) {
				target.state = osprocess.StateExited
			}
		}
		scratch := filepath.Join(t.TempDir(), "scratch")
		testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
		reapWithOps(strings.NewReader(fmt.Sprintf("+%s%d:%d\n+d%s\n", kind, fakeSession, fakeSession, scratch)), ops)
		if _, err := os.Stat(scratch); err != nil {
			t.Errorf("kind %s: directory is gone after an undelivered kill: %v", kind, err)
		}
	}
}

// A marked process may fork before its kill arrives, and one listing may fail.
func TestReaperKillsEveryMarkedProcessBeforeItRemovesDirectories(t *testing.T) {
	table := &fakeProcessTable{}
	table.add(101, markedSession)
	ops := table.reaperOps()
	list, signal := ops.markedProcesses, ops.signalProcess
	listings := 0
	ops.markedProcesses = func(mark string) ([]osprocess.Incarnation, error) {
		if listings++; listings == 1 {
			return nil, syscall.ENOMEM
		}
		return list(mark)
	}
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if inc.PID < 105 {
			table.add(inc.PID+1, markedSession)
		}
		return signal(inc, sig)
	}
	scratch := filepath.Join(t.TempDir(), "scratch")
	testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
	reapWithOps(strings.NewReader("+b/nowhere/mark\n+d"+scratch+"\n"), ops)
	for _, p := range table.procs {
		if p.state != osprocess.StateExited {
			t.Errorf("marked process %d survived", p.inc.PID)
		}
	}
	if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("directory stat = %v after every marked process ended", err)
	}
}

// A process that left the session reserves nothing. What runs under the session
// ID afterwards belongs to others, and the one that left may still use a directory.
func TestReaperSparesAReusedSessionWhoseMemberLeft(t *testing.T) {
	table := &fakeProcessTable{}
	left, other := table.add(101, otherSession), table.add(300, fakeSession)
	scratch := filepath.Join(t.TempDir(), "scratch")
	testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
	lines := fmt.Sprintf("+g%d:%d\n+m%d:101:101\n+d%s\n", fakeSession, fakeSession, fakeSession, scratch)
	reapWithOps(strings.NewReader(lines), table.reaperOps())
	for _, p := range []*fakeProcess{left, other} {
		if len(p.signals) != 0 {
			t.Errorf("process %d is not a member of the session but got %v", p.inc.PID, p.signals)
		}
	}
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("directory of a running process is gone: %v", err)
	}
}

// Only a member that stays in the session through the listing makes it count.
func TestASessionListingCountsOnlyWhileItsWitnessStays(t *testing.T) {
	leave := func(p *fakeProcess) { p.sid = otherSession }
	for name, tc := range map[string]struct {
		before, during func(*fakeProcess)
		counts         bool
	}{
		"stays":                {counts: true},
		"left before":          {before: leave},
		"leaves meanwhile":     {during: leave},
		"ends meanwhile":       {during: func(p *fakeProcess) { p.state = osprocess.StateExited }},
		"unreadable meanwhile": {during: func(p *fakeProcess) { p.unreadable = true }},
	} {
		t.Run(name, func(t *testing.T) {
			table := &fakeProcessTable{}
			witness, listed := table.add(101, fakeSession), table.add(300, fakeSession)
			if tc.before != nil {
				tc.before(witness)
			}
			table.onList = func(int) {
				if tc.during != nil {
					tc.during(witness)
				}
			}
			members, outcome := scanSession(fakeSession, witness.inc, table.ops().processTable)
			if (outcome == scanValid) != tc.counts || slices.Contains(members, listed.inc) != tc.counts {
				t.Errorf("outcome = %v members = %v want counted = %t", outcome, members, tc.counts)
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
		ops := (&fakeProcessTable{}).reaperOps()
		ops.markedProcesses = func(string) ([]osprocess.Incarnation, error) { return nil, listErr }
		reapWithOps(strings.NewReader("+b"+mark+"\n"), ops)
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
