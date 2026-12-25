//go:build unix

package exec

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	trackedSession = 100
	ownSession     = 900 // of a program that left the tracked one
	markedSession  = 700
)

// mortalProcesses is a process table whose processes end when they are killed.
// The sandbox mark holds those of markedSession.
type mortalProcesses struct {
	fakeProcesses
	// answers decides what a signal does to a process in place of ending it.
	answers map[osprocess.Incarnation]func(syscall.Signal) error
}

func newMortalProcesses() *mortalProcesses {
	return &mortalProcesses{
		fakeProcesses: fakeProcesses{sessions: map[osprocess.Incarnation]int{}, phases: map[osprocess.Incarnation]osprocess.Phase{}},
		answers:       map[osprocess.Incarnation]func(syscall.Signal) error{},
	}
}

func (m *mortalProcesses) end(inc osprocess.Incarnation) {
	delete(m.sessions, inc)
	delete(m.phases, inc)
}

func (m *mortalProcesses) companion() reaperOps {
	ops := reaperOps{sessionOps: m.ops(), everyoneListed: func() error { return nil }, drainLimit: 4 * sessionEndPoll}
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if _, running := m.sessions[inc]; !running {
			return os.ErrProcessDone
		}
		if answer := m.answers[inc]; answer != nil {
			return answer(sig)
		}
		if sig == syscall.SIGSTOP {
			m.phases[inc] = osprocess.PhaseStopped
		}
		if sig == syscall.SIGKILL {
			m.end(inc)
		}
		return nil
	}
	ops.signalSupervisor = func(inc osprocess.Incarnation, _ bool) bool { return ops.signalProcess(inc, syscall.SIGKILL) == nil }
	ops.markedProcesses = func(sandboxmark.Launch) ([]osprocess.Incarnation, error) {
		var marked []osprocess.Incarnation
		for inc, session := range m.sessions {
			if session == markedSession {
				marked = append(marked, inc)
			}
		}
		return marked, nil
	}
	return ops
}

// removesDirectory reports whether the companion, told lines, removes a tracked
// directory.
func removesDirectory(t *testing.T, lines string, ops reaperOps) bool {
	t.Helper()
	scratch := filepath.Join(t.TempDir(), "scratch")
	testutil.FailErr(t, "create scratch", os.Mkdir(scratch, 0o700))
	reapWithOps(strings.NewReader(lines+"+d"+scratch+"\n"), ops)
	_, err := os.Stat(scratch)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("look for the directory: %v", err)
	}
	return err != nil
}

// The companion removes directories once each program it had to end is proven to
// have ended, whatever kind of entry named it and whatever kept it.
func TestReaperKeepsDirectoriesUntilEveryProgramHasEnded(t *testing.T) {
	leader, target := osprocess.Incarnation{PID: trackedSession, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	group := trackedGroup(leader)
	kinds := map[string]struct {
		lines   string
		target  osprocess.Incarnation
		session int
	}{
		"group leader":             {group, leader, trackedSession},
		"group member":             {trackedGroup(leader, target), target, trackedSession},
		"member that left":         {trackedGroup(leader, target), target, ownSession},
		"process":                  {fmt.Sprintf("+p%d:%d\n", target.PID, target.Start), target, ownSession},
		"supervisor":               {fmt.Sprintf("+s%d:%d\n", target.PID, target.Start), target, target.PID},
		"process under the mark":   {"+b/nowhere/mark\n", target, markedSession},
		"process without a record": {fmt.Sprintf("+p%d\n", target.PID), target, ownSession},
	}
	faults := map[string]struct {
		apply func(*mortalProcesses, osprocess.Incarnation)
		ends  bool
	}{
		"nothing": {func(*mortalProcesses, osprocess.Incarnation) {}, true},
		"it refuses the signal": {func(m *mortalProcesses, inc osprocess.Incarnation) {
			m.answers[inc] = func(syscall.Signal) error { return syscall.EPERM }
		}, false},
		"it outlives the signal": {func(m *mortalProcesses, inc osprocess.Incarnation) {
			m.answers[inc] = func(syscall.Signal) error { return nil }
		}, false},
		"it cannot be read": {func(m *mortalProcesses, inc osprocess.Incarnation) {
			m.phases[inc] = osprocess.PhaseUnknown
			m.answers[inc] = func(syscall.Signal) error { return procsignal.ErrUnidentified }
		}, false},
		"it ended before": {(*mortalProcesses).end, true},
	}
	for kind, entry := range kinds {
		for fault, tc := range faults {
			t.Run(kind+"/"+fault, func(t *testing.T) {
				table := newMortalProcesses()
				ops := table.companion()
				ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return entry.target, true }
				if entry.target != leader {
					table.sessions[leader] = trackedSession
				}
				table.sessions[entry.target] = entry.session
				tc.apply(table, entry.target)
				if removed := removesDirectory(t, entry.lines, ops); removed != tc.ends {
					t.Errorf("the directory was removed: %t, want %t", removed, tc.ends)
				}
			})
		}
	}
}

// A session whose leader or supervisor is gone still holds what they started.
// The companion signals nobody it cannot know, and keeps the directories.
func TestReaperAsksForTheSessionOfALeaderThatIsGone(t *testing.T) {
	leader := osprocess.Incarnation{PID: trackedSession, Start: 1}
	orphan, later := osprocess.Incarnation{PID: 101, Start: 2}, osprocess.Incarnation{PID: trackedSession, Start: 9}
	for name, tc := range map[string]struct {
		running []osprocess.Incarnation
		failing int
		removed bool
	}{
		"nobody is left":                  {removed: true},
		"a program was never handed over": {running: []osprocess.Incarnation{orphan}},
		"the ID belongs to a later one":   {running: []osprocess.Incarnation{later, orphan}, removed: true},
		"a listing fails":                 {failing: 1, removed: true},
		"every listing fails":             {failing: 1 << 30},
	} {
		for kind, line := range map[string]string{"leader": trackedGroup(leader), "supervisor": fmt.Sprintf("+s%d:%d\n", leader.PID, leader.Start)} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				table := newMortalProcesses()
				table.failing = tc.failing
				for _, inc := range tc.running {
					table.sessions[inc] = trackedSession
				}
				ops := table.companion()
				signals := recordSignals(&ops.sessionOps)
				if removed := removesDirectory(t, line, ops); removed != tc.removed {
					t.Errorf("the directory was removed: %t, want %t", removed, tc.removed)
				}
				for _, inc := range tc.running {
					if inc != later && len(signals.to(inc.PID)) > 0 {
						t.Errorf("process %d is not known as the command's and got %v", inc.PID, signals.to(inc.PID))
					}
				}
			})
		}
	}
}

// A supervisor hears from the kernel when nobody is left. In place of one that is
// gone, a process table that hides processes proves nothing.
func TestReaperTrustsNoListingThatHidesProcessesForASupervisorThatIsGone(t *testing.T) {
	supervisor := osprocess.Incarnation{PID: trackedSession, Start: 1}
	for _, gone := range []bool{true, false} {
		table := newMortalProcesses()
		if !gone {
			table.sessions[supervisor] = trackedSession
		}
		ops := table.companion()
		ops.everyoneListed = func() error { return errors.New("processes are hidden") }
		if removed := removesDirectory(t, fmt.Sprintf("+s%d:%d\n", supervisor.PID, supervisor.Start), ops); removed == gone {
			t.Errorf("with the supervisor gone: %t, the directory was removed: %t", gone, removed)
		}
	}
}

// Ending a session has a limit; whether its programs ended is decided by looking.
func TestReaperRemovesDirectoriesWhenTheLastKillEndsEverything(t *testing.T) {
	leader := osprocess.Incarnation{PID: trackedSession, Start: 1}
	table := newMortalProcesses()
	table.sessions[leader] = trackedSession
	table.answers[leader] = func(sig syscall.Signal) error {
		if sig == syscall.SIGKILL {
			table.end(leader)
		}
		return nil // never seen stopped, so only the end of the time kills it
	}
	if !removesDirectory(t, trackedGroup(leader), table.companion()) {
		t.Error("the directory stayed although every program had ended")
	}
}

// A program under the mark can start another before its kill arrives, and one
// search may fail.
func TestReaperKillsEveryMarkedProcessBeforeItRemovesDirectories(t *testing.T) {
	table := newMortalProcesses()
	table.sessions[osprocess.Incarnation{PID: 101, Start: 1}] = markedSession
	ops := table.companion()
	ops.drainLimit = reaperDrainTimeout
	search, signal := ops.markedProcesses, ops.signalProcess
	searches := 0
	ops.markedProcesses = func(mark sandboxmark.Launch) ([]osprocess.Incarnation, error) {
		if searches++; searches == 1 {
			return nil, syscall.ENOMEM
		}
		return search(mark)
	}
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if inc.PID < 105 {
			table.sessions[osprocess.Incarnation{PID: inc.PID + 1, Start: 1}] = markedSession
		}
		return signal(inc, sig)
	}
	if !removesDirectory(t, "+b/nowhere/mark\n", ops) || len(table.sessions) > 0 {
		t.Errorf("processes %v survived, or the directory did", table.sessions)
	}
}

// Not finding anybody because no search works proves nothing. The mark stays with
// the directories, so that a later look can still find who ran under it.
func TestReaperKeepsTheMarkOfASearchThatNeverWorks(t *testing.T) {
	for _, fails := range []bool{false, true} {
		mark := filepath.Join(t.TempDir(), "mark")
		testutil.FailErr(t, "create mark", os.Mkdir(mark, 0o700))
		ops := newMortalProcesses().companion()
		if fails {
			ops.markedProcesses = func(sandboxmark.Launch) ([]osprocess.Incarnation, error) { return nil, syscall.ENOMEM }
		}
		removed := removesDirectory(t, "+b"+mark+"\n", ops)
		_, err := os.Stat(mark)
		if removed == fails || errors.Is(err, os.ErrNotExist) == fails {
			t.Errorf("every search fails: %t; the directory was removed: %t, looking for the mark returned %v", fails, removed, err)
		}
	}
}

// A listing that misses a program says so. What it did find is ended all the
// same, and the end is not proven before one listing has missed nobody.
func TestReaperEndsWhatAnIncompleteListingFound(t *testing.T) {
	leader := osprocess.Incarnation{PID: trackedSession, Start: 1}
	found, missed := osprocess.Incarnation{PID: 101, Start: 2}, osprocess.Incarnation{PID: 102, Start: 3}
	for name, tc := range map[string]struct {
		listings int
		ended    bool
	}{"one listing misses it": {1, true}, "every listing misses it": {1 << 30, false}} {
		t.Run(name, func(t *testing.T) {
			table := newMortalProcesses()
			for _, inc := range []osprocess.Incarnation{leader, found, missed} {
				table.sessions[inc] = trackedSession
			}
			table.unread = map[osprocess.Incarnation]int{missed: tc.listings}
			if removed := removesDirectory(t, trackedGroup(leader), table.companion()); removed != tc.ended {
				t.Errorf("the directory was removed: %t, want %t", removed, tc.ended)
			}
			if _, running := table.sessions[found]; running {
				t.Error("the program that was listed is still running")
			}
			if _, running := table.sessions[missed]; running == tc.ended {
				t.Errorf("the program that was missed is running: %t, want %t", running, !tc.ended)
			}
		})
	}
}

// A debugger can let a program go that it holds. So a session is trusted only
// while the end's own stop holds its keeper.
func TestReaperStopsAProgramThatADebuggerHolds(t *testing.T) {
	leader, child := osprocess.Incarnation{PID: trackedSession, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	table := newMortalProcesses()
	table.sessions[leader] = trackedSession
	table.phases[leader] = osprocess.PhaseStopped
	ops := table.companion()
	list, signal := ops.sessionMembers, ops.signalProcess
	held := false // by the end's own stop
	ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
		found, err := list(sid)
		if _, running := table.sessions[leader]; running && !held {
			// Let go during the listing, it starts a program that the listing misses.
			table.sessions[child] = trackedSession
		}
		return found, err
	}
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		held = held || inc == leader && sig == syscall.SIGSTOP
		return signal(inc, sig)
	}
	if !removesDirectory(t, trackedGroup(leader), ops) || len(table.sessions) > 0 {
		t.Errorf("processes %v survived, or the directory did", table.sessions)
	}
}

// A process that was never identified, or whose arguments cannot be read, has not
// ended for that. Nobody is signalled without knowing whom.
func TestAnUnidentifiedProcessHasNotEnded(t *testing.T) {
	target := osprocess.Incarnation{PID: 101}
	for _, kind := range []string{"g", "p", "s"} {
		for phase, ends := range map[osprocess.Phase]bool{osprocess.PhaseUnknown: false, osprocess.PhaseGone: true} {
			table := newMortalProcesses()
			ops := table.companion()
			ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return osprocess.Incarnation{}, false }
			table.phases[target] = phase
			if removed := removesDirectory(t, fmt.Sprintf("+%s%d\n", kind, target.PID), ops); removed != ends {
				t.Errorf("entry %s with phase %v: the directory was removed: %t, want %t", kind, phase, removed, ends)
			}
		}
	}
	first := osprocess.Incarnation{PID: 101, Start: 1}
	table := newMortalProcesses()
	table.sessions[first] = first.PID
	ops := table.companion()
	ops.supervises = func(osprocess.Incarnation) (bool, error) { return false, syscall.EMFILE }
	if err := ops.endRecorded(first); !errors.Is(err, ErrStopIncomplete) || !errors.Is(err, syscall.EMFILE) {
		t.Errorf("the end of a command that could not be read returned %v", err)
	}
	if _, running := table.sessions[first]; !running {
		t.Error("a command was killed though nobody knew whether it is a supervisor")
	}
}
