//go:build unix

package exec

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// fakeProcesses is a process table with the session of each process.
type fakeProcesses struct {
	sessions map[osprocess.Incarnation]int
	phases   map[osprocess.Incarnation]osprocess.Phase
	signals  []osprocess.Incarnation
	// failing is how many listings fail before one succeeds.
	failing int
	// unread counts the listings that cannot read a program and miss it.
	unread map[osprocess.Incarnation]int
	// listed runs after each successful listing.
	listed func()
}

func (f *fakeProcesses) ops() sessionOps {
	return sessionOps{
		sessionMembers: func(sid int) ([]osprocess.Incarnation, error) {
			if f.failing > 0 {
				f.failing--
				return nil, syscall.EMFILE
			}
			var members []osprocess.Incarnation
			var err error
			for inc, session := range f.sessions {
				switch {
				case session != sid:
				case f.unread[inc] > 0:
					f.unread[inc]--
					err = syscall.EMFILE
				default:
					members = append(members, inc)
				}
			}
			if f.listed != nil {
				f.listed()
			}
			return members, err
		},
		inSession: func(inc osprocess.Incarnation, sid int) bool { return f.sessions[inc] == sid },
		phase: func(inc osprocess.Incarnation) osprocess.Phase {
			if phase, set := f.phases[inc]; set {
				return phase
			}
			if _, running := f.sessions[inc]; running {
				return osprocess.PhaseRunning
			}
			return osprocess.PhaseGone
		},
		signalProcess: func(inc osprocess.Incarnation, _ syscall.Signal) error {
			f.signals = append(f.signals, inc)
			return nil
		},
		endLimit: 4 * sessionEndPoll,
	}
}

// A session whose known members have all gone is over only when a listing of it
// proves that, and nobody is signalled whom the command is not known to have started.
func TestSessionIsOverOnlyWhenItsListingShowsNobody(t *testing.T) {
	leader, member := osprocess.Incarnation{PID: 100, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	stranger, later := osprocess.Incarnation{PID: 102, Start: 3}, osprocess.Incarnation{PID: leader.PID, Start: 9}
	const always = 1 << 30
	for name, test := range map[string]struct {
		table fakeProcesses
		ends  int // listings after which everyone listed has gone
		over  bool
	}{
		"nobody is left":                        {over: true},
		"a program was never listed before":     {table: fakeProcesses{sessions: map[osprocess.Incarnation]int{stranger: leader.PID}}},
		"that program ends":                     {table: fakeProcesses{sessions: map[osprocess.Incarnation]int{stranger: leader.PID}}, ends: 2, over: true},
		"only its parent's wait is outstanding": {table: fakeProcesses{sessions: map[osprocess.Incarnation]int{stranger: leader.PID}, phases: map[osprocess.Incarnation]osprocess.Phase{stranger: osprocess.PhaseExited}}, over: true},
		"a later session has the ID":            {table: fakeProcesses{sessions: map[osprocess.Incarnation]int{later: leader.PID, stranger: leader.PID}}, over: true},
		"a listing fails":                       {table: fakeProcesses{failing: 1}, over: true},
		"every listing fails":                   {table: fakeProcesses{failing: always}},
	} {
		t.Run(name, func(t *testing.T) {
			table := test.table
			looks := 0
			table.listed = func() {
				if looks++; looks == test.ends {
					clear(table.sessions)
				}
			}
			err := table.ops().newSessionEnd(leader, false, []osprocess.Incarnation{leader, member}).run()
			if (err == nil) != test.over {
				t.Errorf("the end reported %v, want the session over: %t", err, test.over)
			}
			if len(table.signals) > 0 {
				t.Errorf("signalled %v, which nobody knew as the command's", table.signals)
			}
		})
	}
}

// A listing during which the keeper ended does not count: the session ID may have
// been given away. The end goes on with another member as the keeper, and only
// without one does it leave a program that it never listed.
func TestAKeeperThatEndsDuringAListingIsReplaced(t *testing.T) {
	leader, member := osprocess.Incarnation{PID: trackedSession, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	unlisted := osprocess.Incarnation{PID: 102, Start: 3}
	for _, another := range []bool{true, false} {
		t.Run(fmt.Sprintf("another member runs %t", another), func(t *testing.T) {
			table := newMortalProcesses()
			table.sessions[leader], table.sessions[unlisted] = trackedSession, trackedSession
			known := []osprocess.Incarnation{leader}
			if another {
				table.sessions[member] = trackedSession
				known = append(known, member)
			}
			table.listed = func() { table.end(leader) }
			ops := table.companion().sessionOps
			signals := recordSignals(&ops)
			err := ops.newSessionEnd(leader, false, known).run()
			_, left := table.sessions[unlisted]
			if left == another || (err == nil) != another {
				t.Errorf("the end returned %v and left the unlisted program: %t", err, left)
			}
			if !another && len(signals.to(unlisted.PID)) > 0 {
				t.Errorf("the unlisted program got %v", signals.to(unlisted.PID))
			}
		})
	}
}

// The guard and the companion forget a program only when it is proven to have
// ended, whatever a look at it returns.
func TestAProgramIsForgottenOnlyWhenItHasEnded(t *testing.T) {
	leader, member := osprocess.Incarnation{PID: 100, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	for phase, ended := range map[osprocess.Phase]bool{
		osprocess.PhaseGone: true, osprocess.PhaseExited: true,
		osprocess.PhaseRunning: false, osprocess.PhaseStopped: false, osprocess.PhaseUnknown: false,
	} {
		t.Run(fmt.Sprintf("phase %d", phase), func(t *testing.T) {
			table := &fakeProcesses{phases: map[osprocess.Incarnation]osprocess.Phase{member: phase}}
			forgotten := map[string]bool{}

			guard := &unixGuard{ops: guardOps{sessionOps: table.ops()}, leader: leader, reaped: true,
				snapshot: []osprocess.Incarnation{member}, untrack: func() { forgotten["guard"] = true }}
			if err := guard.release(); err != nil {
				t.Errorf("a command that was not stopped reported %v", err)
			}

			group := trackedGroup(leader, member) + fmt.Sprintf("-g%d:%d\n", leader.PID, leader.Start)
			entries := readReaperEntriesWithOps(strings.NewReader(group), reaperOps{sessionOps: table.ops()})
			forgotten["companion"] = len(entries) == 0

			for _, who := range []string{"guard", "companion"} {
				if forgotten[who] != ended {
					t.Errorf("the %s forgot the program: %t, want %t", who, forgotten[who], ended)
				}
			}
		})
	}
	var table fakeProcesses
	table.failing = 1
	guard := &unixGuard{ops: guardOps{sessionOps: table.ops()}, leader: leader, reaped: true, snapshotErr: errors.New("no table"), untrack: func() { t.Error("forgot a session that was never listed") }}
	if err := guard.release(); err != nil {
		t.Errorf("a command that was not stopped reported %v", err)
	}
}

// A listing counts only if the session was still reserved after it. When that
// cannot be told, whom it found is looked for again and not taken for a stranger.
func TestAListingThatMayNotCountIsRepeated(t *testing.T) {
	leader, keeper := osprocess.Incarnation{PID: 100, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	started := osprocess.Incarnation{PID: 102, Start: 3}
	table := newMortalProcesses()
	table.sessions[keeper] = leader.PID
	ops := table.companion().sessionOps
	members, inSession, missed := ops.sessionMembers, ops.inSession, false
	ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
		if table.phases[keeper] == osprocess.PhaseStopped && !missed {
			table.sessions[started] = leader.PID // before the keeper stopped
		}
		return members(sid)
	}
	ops.inSession = func(inc osprocess.Incarnation, sid int) bool {
		if _, there := table.sessions[started]; there && !missed {
			missed = true
			return false
		}
		return inSession(inc, sid)
	}
	if err := ops.newSessionEnd(leader, false, []osprocess.Incarnation{keeper}).run(); err != nil || len(table.sessions) != 0 {
		t.Errorf("the end returned %v and left %v", err, table.sessions)
	}
	if !missed {
		t.Error("no look at the keeper failed")
	}
}

// Whoever stops a command goes on only if its programs alone are what is left.
func TestOnlyProgramsLeftHidesNoOtherFailure(t *testing.T) {
	left := stopIncomplete(syscall.EPERM)
	for name, tc := range map[string]struct {
		err  error
		only bool
	}{
		"nothing":                   {nil, false},
		"another failure":           {syscall.ENOSPC, false},
		"a program":                 {left, true},
		"the bare mark":             {ErrStopIncomplete, true},
		"several jobs":              {errors.Join(left, fmt.Errorf("job 2: %w", left)), true},
		"a wrapped stop":            {fmt.Errorf("cancel worker: %w", errors.Join(left)), true},
		"a program and a deadline":  {errors.Join(left, syscall.ETIMEDOUT), false},
		"another failure in a wrap": {fmt.Errorf("cancel worker: %w", errors.Join(left, syscall.ENOSPC)), false},
	} {
		if got := OnlyProgramsLeft(tc.err); got != tc.only {
			t.Errorf("%s: only programs are left: %t, want %t", name, got, tc.only)
		}
	}
}

// Both the guard and the companion end a known member that left the session
// without touching a reused session number, retry a temporary signal error, and
// catch a late program started before the keeper was stopped.
func TestGuardAndCompanionEndSessionsAcrossEdgeCases(t *testing.T) {
	leader := osprocess.Incarnation{PID: trackedSession, Start: 1}
	member := osprocess.Incarnation{PID: 101, Start: 2}
	newLeader := osprocess.Incarnation{PID: trackedSession, Start: 9}
	stranger := osprocess.Incarnation{PID: 103, Start: 10}
	late := osprocess.Incarnation{PID: 104, Start: 4}

	cases := map[string]struct {
		setup func() (*mortalProcesses, []osprocess.Incarnation, []osprocess.Incarnation, []osprocess.Incarnation)
	}{
		"a known member leaves the session and the number is used again": {
			setup: func() (*mortalProcesses, []osprocess.Incarnation, []osprocess.Incarnation, []osprocess.Incarnation) {
				table := newMortalProcesses()
				table.sessions[member] = ownSession
				table.sessions[newLeader] = trackedSession
				table.sessions[stranger] = trackedSession
				return table, []osprocess.Incarnation{member}, []osprocess.Incarnation{member}, []osprocess.Incarnation{newLeader, stranger}
			},
		},
		"a signal gets a temporary error": {
			setup: func() (*mortalProcesses, []osprocess.Incarnation, []osprocess.Incarnation, []osprocess.Incarnation) {
				table := newMortalProcesses()
				table.sessions[member] = trackedSession
				failedOnce := false
				table.answers[member] = func(sig syscall.Signal) error {
					if !failedOnce {
						failedOnce = true
						return syscall.EAGAIN
					}
					if sig == syscall.SIGSTOP {
						table.phases[member] = osprocess.PhaseStopped
					}
					if sig == syscall.SIGKILL {
						table.end(member)
					}
					return nil
				}
				return table, []osprocess.Incarnation{member}, []osprocess.Incarnation{member}, nil
			},
		},
		"a late program outside the leader's group": {
			setup: func() (*mortalProcesses, []osprocess.Incarnation, []osprocess.Incarnation, []osprocess.Incarnation) {
				table := newMortalProcesses()
				table.sessions[member] = trackedSession
				spawned := false
				table.listed = func() {
					if !spawned && table.phases[member] != osprocess.PhaseStopped {
						spawned = true
						table.sessions[late] = trackedSession
					}
				}
				return table, []osprocess.Incarnation{member}, []osprocess.Incarnation{member, late}, nil
			},
		},
	}

	for name, tc := range cases {
		for _, path := range []string{"guard", "companion"} {
			t.Run(path+"/"+name, func(t *testing.T) {
				table, known, wantEnded, wantSpared := tc.setup()
				ops := table.companion()
				signals := recordSignals(&ops.sessionOps)

				if path == "guard" {
					guard := &unixGuard{
						ops:        guardOps{sessionOps: ops.sessionOps},
						leader:     leader,
						reaped:     true,
						terminated: true,
						snapshot:   known,
					}
					if err := guard.release(); err != nil {
						t.Fatalf("guard.release() = %v, want nil", err)
					}
				} else {
					if !removesDirectory(t, trackedGroup(leader, known...), ops) {
						t.Fatal("companion kept directory after all owned programs should have ended")
					}
				}

				for _, inc := range wantEnded {
					if _, running := table.sessions[inc]; running {
						t.Errorf("owned program %+v is still running", inc)
					}
				}
				for _, inc := range wantSpared {
					if _, running := table.sessions[inc]; !running {
						t.Errorf("unrelated program %+v was killed", inc)
					}
					if got := signals.to(inc.PID); len(got) > 0 {
						t.Errorf("unrelated program %+v received signals %v", inc, got)
					}
				}
			})
		}
	}
}

// The companion's register is keyed by full incarnation across add, member, and
// release: a reused PID stands beside an earlier one without replacing it or
// dropping its living members, and a late release for the earlier incarnation
// never removes the later one.
func TestReaperRegisterKeysByFullIncarnation(t *testing.T) {
	first := osprocess.Incarnation{PID: 100, Start: 1}
	second := osprocess.Incarnation{PID: 100, Start: 9}
	livingMember := osprocess.Incarnation{PID: 101, Start: 2}
	endedMember := osprocess.Incarnation{PID: 102, Start: 3}

	t.Run("late release keeps reused PID and old living members", func(t *testing.T) {
		table := &fakeProcesses{
			sessions: map[osprocess.Incarnation]int{
				second:       second.PID,
				livingMember: first.PID,
			},
			phases: map[osprocess.Incarnation]osprocess.Phase{
				endedMember: osprocess.PhaseGone,
			},
		}
		lines := trackedGroup(first, livingMember, endedMember) +
			trackedGroup(second) +
			fmt.Sprintf("-g%d:%d\n", first.PID, first.Start)
		entries := readReaperEntriesWithOps(strings.NewReader(lines), reaperOps{sessionOps: table.ops()})

		secondEntry := entries[reaperKey{kind: reaperGroup, inc: second}]
		if secondEntry == nil || secondEntry.leader != second || secondEntry.count != 1 {
			t.Fatalf("second incarnation entry = %+v, want active entry for %+v", secondEntry, second)
		}
		firstEntry := entries[reaperKey{kind: reaperGroup, inc: first}]
		if firstEntry == nil || len(firstEntry.members) != 1 || firstEntry.members[0] != livingMember {
			t.Fatalf("first incarnation entry = %+v, want living member %+v retained", firstEntry, livingMember)
		}
	})

	t.Run("release without start time removes only the matching unstarted entry", func(t *testing.T) {
		table := &fakeProcesses{sessions: map[osprocess.Incarnation]int{second: second.PID}}
		ops := reaperOps{sessionOps: table.ops()}
		ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return osprocess.Incarnation{}, false }
		lines := fmt.Sprintf("+p%d\n+p%d:%d\n-p%d\n", first.PID, second.PID, second.Start, first.PID)
		entries := readReaperEntriesWithOps(strings.NewReader(lines), ops)
		if entries[reaperKey{kind: reaperProcess, inc: osprocess.Incarnation{PID: first.PID}}] != nil {
			t.Fatal("unstarted entry was not removed by its matching release")
		}
		if entries[reaperKey{kind: reaperProcess, inc: second}] == nil {
			t.Fatal("release without start time removed entry with a recorded start time")
		}
	})
}
