//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// startStoppable starts a leader with one child, which no group signal reaches.
// The child runs script with its report path as $1; the leader then runs rest.
func startStoppable(t *testing.T, script, rest string) (*unixGuard, *exec.Cmd, osprocess.Incarnation) {
	t.Helper()
	dir := t.TempDir()
	child, pidFile := filepath.Join(dir, "child.sh"), filepath.Join(dir, "child.pid")
	testutil.FailErr(t, "write child", os.WriteFile(child, []byte(script), 0o600))
	raw, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	guard := raw.(*unixGuard)
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sh", "-c",
		fmt.Sprintf("set -m; sh %s %s & %s", strconv.Quote(child), strconv.Quote(pidFile), rest))
	guard.configure(cmd)
	keepJobsOutOfTheGroupSignal(guard)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	inc, ok := osprocess.IncarnationOf(waitForPIDFile(t, pidFile))
	if !ok {
		t.Fatal("child incarnation unreadable")
	}
	t.Cleanup(func() { _ = procsignal.Signal(inc, syscall.SIGKILL) })
	return guard, cmd, inc
}

const reportPID = "echo $$ > \"$1.tmp\" && mv \"$1.tmp\" \"$1\"\n"

// stopAndSettle ends a command the way its caller does: a running leader exits
// on the stop, an exited one was reaped before it.
func stopAndSettle(guard *unixGuard, cmd *exec.Cmd, leaderRuns bool) error {
	if leaderRuns {
		guard.terminate(cmd)
		_ = guard.wait(cmd)
		return guard.release()
	}
	_ = guard.wait(cmd)
	guard.terminate(cmd)
	return guard.release()
}

// afterLooks calls act once the guard has looked at inc several times since the
// stop, which it does only while it waits for it.
func afterLooks(guard *unixGuard, inc osprocess.Incarnation, act func()) {
	const looks = 6
	seen := 0
	phase := guard.ops.phase
	guard.ops.phase = func(asked osprocess.Incarnation) osprocess.Phase {
		if asked == inc {
			if seen++; seen == looks {
				act()
			}
		}
		return phase(asked)
	}
}

func TestStoppedCommandGivesChildrenTheirTimeToExit(t *testing.T) {
	forced := func(signals []syscall.Signal) bool {
		return slices.ContainsFunc(signals, func(sig syscall.Signal) bool { return sig != syscall.SIGTERM })
	}
	for name, rest := range map[string]string{"the shell exits on the stop": "wait", "the shell had exited": "exit 0"} {
		t.Run(name, func(t *testing.T) {
			t.Run("a child that finishes is not forced", func(t *testing.T) {
				dir := t.TempDir()
				proceed, saved := filepath.Join(dir, "proceed"), filepath.Join(dir, "saved")
				testutil.FailErr(t, "create pipe", syscall.Mkfifo(proceed, 0o600))
				guard, cmd, child := startStoppable(t, fmt.Sprintf(
					"exec 3<>%s\ntrap 'read -r go <&3; echo saved > %s; exit 0' TERM\n%swhile :; do sleep 30 & wait; done\n",
					strconv.Quote(proceed), strconv.Quote(saved), reportPID), rest)
				signals := recordSignals(&guard.ops.sessionOps)
				guard.ops.afterFunc = func(time.Duration, func()) func() bool { return func() bool { return true } }
				afterLooks(guard, child, func() {
					pipe, err := os.OpenFile(proceed, os.O_RDWR, 0) // #nosec G304 -- the test's own pipe
					testutil.FailErr(t, "open pipe", err)
					t.Cleanup(func() { _ = pipe.Close() })
					_, err = pipe.WriteString("go\n")
					testutil.FailErr(t, "let the child finish", err)
				})
				err := stopAndSettle(guard, cmd, rest == "wait")
				if forced(signals.to(child.PID)) {
					t.Fatalf("the child got %v before its time was over", signals.to(child.PID))
				}
				if _, err := os.Stat(saved); err != nil {
					t.Fatalf("the child did not finish its work: %v", err)
				}
				if err != nil {
					t.Fatalf("a complete stop reported %v", err)
				}
			})
			t.Run("a child that stays is ended when the time is over", func(t *testing.T) {
				guard, cmd, child := startStoppable(t, "trap '' TERM\n"+reportPID+"while :; do sleep 30; done\n", rest)
				signals := recordSignals(&guard.ops.sessionOps)
				var end func()
				guard.ops.afterFunc = func(grace time.Duration, fn func()) func() bool {
					if grace != TerminateGrace {
						t.Errorf("grace = %v, want %v", grace, TerminateGrace)
					}
					end = fn
					return func() bool { return true }
				}
				afterLooks(guard, child, func() {
					if forced(signals.to(child.PID)) {
						t.Errorf("the child got %v before its time was over", signals.to(child.PID))
					}
					go end()
				})
				_ = stopAndSettle(guard, cmd, rest == "wait")
				if !slices.Contains(signals.to(child.PID), syscall.SIGKILL) {
					t.Fatalf("the child got only %v and was left running", signals.to(child.PID))
				}
				waitForProcessGone(t, child.PID)
			})
		})
	}
}

// A process number that was a session's ID can name another session once every
// member has left the first.
func TestStopSparesASessionThatTookOverTheID(t *testing.T) {
	startSession := func(t *testing.T) osprocess.Incarnation {
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sleep", "30")
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		testutil.FailErr(t, "start session", cmd.Start())
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		inc, ok := osprocess.IncarnationOf(cmd.Process.Pid)
		if !ok {
			t.Fatal("session leader incarnation unreadable")
		}
		return inc
	}
	for _, name := range []string{"guard", "companion"} {
		t.Run(name, func(t *testing.T) {
			// The member started a session of its own; the ID now lists the other.
			member, other := startSession(t), startSession(t)
			listed := func(int) ([]osprocess.Incarnation, error) { return []osprocess.Incarnation{other}, nil }
			var signals *signalRecord
			raw, err := newRunGuard(ProcessPriorityNormal)
			testutil.FailErr(t, "newRunGuard", err)
			guard := raw.(*unixGuard)
			cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "true")
			guard.configure(cmd)
			testutil.FailErr(t, "start leader", cmd.Start())
			testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
			testutil.FailErr(t, "guard wait", guard.wait(cmd))
			if name == "guard" {
				signals = recordSignals(&guard.ops.sessionOps)
				guard.ops.sessionMembers = listed
				guard.snapshot = []osprocess.Incarnation{member}
				guard.terminate(cmd)
				guard.release()
			} else {
				guard.release()
				ops := defaultReaperOps()
				signals = recordSignals(&ops.sessionOps)
				ops.sessionMembers = listed
				reapWithOps(strings.NewReader(trackedGroup(guard.leader, member)), ops)
			}
			if len(signals.to(member.PID)) == 0 {
				t.Error("the member that left the session was not stopped")
			}
			if len(signals.to(other.PID)) != 0 {
				t.Errorf("the other session got %v", signals.to(other.PID))
			}
		})
	}
}

// Settling a stop has one end, however many steps it takes. A program that
// outlived it gets no further signal, and the last look decides whether it is
// reported and stays tracked.
func TestStopThatRanOutOfTimeIsNotRepeated(t *testing.T) {
	for name, endsLate := range map[string]bool{"the program stays": false, "the program ends before the last look": true} {
		t.Run(name, func(t *testing.T) {
			guard, cmd, child := startStoppable(t, "trap '' TERM\n"+reportPID+"exec sleep 30\n", "wait")
			deliver := guard.ops.signalProcess
			guard.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
				if inc == child {
					return nil
				}
				return deliver(inc, sig)
			}
			signals := recordSignals(&guard.ops.sessionOps)
			untrack, forgotten := guard.untrack, false
			guard.untrack = func() { forgotten = true; untrack() }
			guard.ops.endLimit = sessionEndPoll
			guard.ops.afterFunc = func(_ time.Duration, fn func()) func() bool {
				go fn()
				return func() bool { return true }
			}
			guard.terminate(cmd)
			_ = guard.wait(cmd)
			ended := signals.to(child.PID)
			if !slices.Contains(ended, syscall.SIGKILL) {
				t.Fatalf("the child got only %v before its command settled", ended)
			}
			if endsLate {
				testutil.FailErr(t, "end the child", procsignal.Signal(child, syscall.SIGKILL))
				// On macOS an exiting program leaves the session's list before it has ended.
				testutil.WaitFor(t, "the child has ended", func() bool { return !child.Phase().MayRun() })
			}
			if err := guard.release(); errors.Is(err, ErrStopIncomplete) == endsLate {
				t.Errorf("the stop reported %v, want it complete: %t", err, endsLate)
			}
			if forgotten != endsLate {
				t.Errorf("the companion was told to forget the command: %t, want %t", forgotten, endsLate)
			}
			if after := signals.to(child.PID); len(after) != len(ended) {
				t.Errorf("the child got %v after the end that got it %v", after[len(ended):], ended)
			}
		})
	}
}

// The end of the grace and the settling of the command can meet in any order.
// They share one end.
func TestKillAndReleaseShareOneEnd(t *testing.T) {
	leader, member := osprocess.Incarnation{PID: trackedSession, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	for order, meet := range map[string]func(kill, release func()){
		"the kill comes first": func(kill, release func()) { kill(); release() },
		"the kill comes late":  func(kill, release func()) { release(); kill() },
		"both at once": func(kill, release func()) {
			var both sync.WaitGroup
			both.Go(kill)
			both.Go(release)
			both.Wait()
		},
	} {
		for _, stays := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/the program stays %t", order, stays), func(t *testing.T) {
				table := newMortalProcesses()
				table.sessions[member] = trackedSession
				if stays {
					table.answers[member] = func(syscall.Signal) error { return nil }
				}
				ops := table.companion().sessionOps
				signals := recordSignals(&ops)
				forgotten := false
				guard := &unixGuard{ops: guardOps{sessionOps: ops}, leader: leader, reaped: true, terminated: true,
					snapshot: []osprocess.Incarnation{member}, untrack: func() { forgotten = true }}
				var err error
				meet(func() { guard.kill(nil) }, func() { err = guard.release() })
				if errors.Is(err, ErrStopIncomplete) != stays || forgotten == stays {
					t.Errorf("settled with %v and forgotten %t although the program stays: %t", err, forgotten, stays)
				}
				kills := slices.DeleteFunc(signals.to(member.PID), func(sig syscall.Signal) bool { return sig != syscall.SIGKILL })
				if len(kills) != 1 {
					t.Errorf("the program was killed %d times, want once", len(kills))
				}
			})
		}
	}
}

// Whoever still holds a settled command reaches none of its programs, however it
// ended and whatever is asked for.
func TestASettledCommandIsNotSignalled(t *testing.T) {
	leader, member := osprocess.Incarnation{PID: trackedSession, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	calls := map[string]func(*unixGuard, *exec.Cmd){
		"terminate": (*unixGuard).terminate,
		"kill":      (*unixGuard).kill,
		"relay":     func(guard *unixGuard, cmd *exec.Cmd) { guard.relay(cmd, syscall.SIGINT) },
		"its held stop is delivered": func(guard *unixGuard, cmd *exec.Cmd) {
			guard.mu.Lock()
			defer guard.mu.Unlock()
			guard.deliverTerminateLocked(cmd)
		},
	}
	for name, call := range calls {
		for _, stopped := range []bool{false, true} {
			for _, supervised := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/stopped %t/supervised %t", name, stopped, supervised), func(t *testing.T) {
					table := newMortalProcesses()
					// The leader's entry stays for as long as somebody could take it for alive.
					table.sessions[leader], table.sessions[member] = trackedSession, trackedSession
					table.answers[member] = func(syscall.Signal) error { return nil }
					companion := table.companion()
					signals := recordSignals(&companion.sessionOps)
					guard := &unixGuard{ops: guardOps{sessionOps: companion.sessionOps, signalSupervisor: companion.signalSupervisor},
						leader: leader, supervised: supervised, reaped: true, terminated: stopped, snapshot: []osprocess.Incarnation{member}}
					guard.ops.afterFunc = func(time.Duration, func()) func() bool { return func() bool { return true } }
					_ = guard.release()
					before := len(signals.to(member.PID)) + len(signals.to(leader.PID))
					call(guard, &exec.Cmd{})
					if after := len(signals.to(member.PID)) + len(signals.to(leader.PID)); after != before {
						t.Errorf("the settled command got %d signals", after-before)
					}
				})
			}
		}
	}
}

// One command that is slow to end holds up nobody but those who ask for its
// result: a caller that stops several commands gets on to the next.
func TestAnEndInProgressHoldsUpNoOtherCaller(t *testing.T) {
	leader, member := osprocess.Incarnation{PID: trackedSession, Start: 1}, osprocess.Incarnation{PID: 101, Start: 2}
	table := newMortalProcesses()
	table.sessions[member] = trackedSession
	ops := table.companion().sessionOps
	ending, proceed := make(chan struct{}), make(chan struct{})
	var once sync.Once
	list := ops.sessionMembers
	ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
		once.Do(func() { close(ending); <-proceed })
		return list(sid)
	}
	signals := recordSignals(&ops)
	guard := &unixGuard{ops: guardOps{sessionOps: ops}, leader: leader, reaped: true, terminated: true, snapshot: []osprocess.Incarnation{member}}
	cmd := &exec.Cmd{}
	go guard.kill(cmd)
	testutil.AwaitClosed(t, "the end begins", ending)

	others := make(chan struct{})
	go func() {
		defer close(others)
		guard.terminate(cmd)
		guard.kill(cmd)
		guard.relay(cmd, syscall.SIGTERM)
		guard.settledProcesses()
		guard.confirmEnding(cmd, nil)
	}()
	testutil.AwaitClosed(t, "the other callers return", others)
	if got := signals.to(member.PID); len(got) > 0 {
		t.Errorf("the other callers sent %v beside the end", got)
	}
	released := make(chan struct{})
	var err error
	var running bool
	go func() {
		defer close(released)
		err = guard.release()
		_, running = table.sessions[member]
	}()
	close(proceed)
	testutil.AwaitClosed(t, "the command settles", released)
	if err != nil || running {
		t.Errorf("the command settled with %v while its program ran: %t", err, running)
	}
}

// What a program starts in answer to a stop is its own way to finish. It is not asked
// to exit, and it has the rest of the time. Then it is killed like everyone else.
func TestAnAnswerToAStopHasTheRestOfTheTime(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		cleanup string
		want    []syscall.Signal
	}{
		"a clean-up that ends":       {cleanup: "sleep 0.2; echo done > \"$1.done\"\n"},
		"a clean-up that never ends": {cleanup: "while :; do sleep 0.01; done\n", want: []syscall.Signal{syscall.SIGKILL}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			script := filepath.Join(t.TempDir(), "cleanup.sh")
			testutil.FailErr(t, "write clean-up", os.WriteFile(script, []byte(reportPID+test.cleanup), 0o600))
			pidFile := script + ".pid"
			guard, cmd, _ := startStoppable(t, reportPID+"exec sleep 30\n",
				fmt.Sprintf("trap 'sh %s %s; exit 0' TERM; wait", strconv.Quote(script), strconv.Quote(pidFile)))
			signals := recordSignals(&guard.ops.sessionOps)
			testutil.FailErr(t, "stop", stopAndSettle(guard, cmd, true))
			got := slices.DeleteFunc(signals.to(waitForPIDFile(t, pidFile)), func(sig syscall.Signal) bool { return sig == syscall.SIGSTOP })
			if !slices.Equal(slices.Compact(got), test.want) {
				t.Errorf("the clean-up was sent %v, want %v", got, test.want)
			}
			if _, err := os.Stat(pidFile + ".done"); (err == nil) != (test.want == nil) {
				t.Errorf("looking for what the clean-up wrote: %v", err)
			}
		})
	}
}

// A request that a program can answer reaches each program that ran when it was made
// once, wherever the program stands, whoever sends the request and whether or not
// the first look shows it. A program that starts later is not sent it.
func TestARequestReachesEachProgramThatRanOnce(t *testing.T) {
	t.Parallel()
	const report = `echo $! > "$0.tmp" && mv "$0.tmp" "$0"; `
	programs := map[string]struct {
		script string
		// late marks a program that the shell starts when the request reaches it,
		// missed one that the first look at the session does not show.
		late, missed bool
	}{
		"the shell itself":                          {script: `echo $$ > "$0.tmp" && mv "$0.tmp" "$0"; while :; do sleep 0.01; done`},
		"one in the shell's group":                  {script: `sleep 30 & ` + report + `wait`},
		"one in a group of its own":                 {script: `set -m; sleep 30 & ` + report + `wait`},
		"one that is just being started":            {script: `sleep 30 & ` + report + `wait`, missed: true},
		"one that the request starts":               {script: `trap 'sleep 30 & ` + report + `wait' TERM INT HUP; : > "$0.ready"; while :; do sleep 0.01; done`, late: true},
		"one that is started in a group of its own": {script: `trap 'set -m; sleep 30 & ` + report + `wait' TERM INT HUP; : > "$0.ready"; while :; do sleep 0.01; done`, late: true},
	}
	requests := map[string]struct {
		sig  syscall.Signal
		send func(*unixGuard, *exec.Cmd)
	}{
		"a stop":              {syscall.SIGTERM, (*unixGuard).terminate},
		"an interrupt":        {syscall.SIGINT, func(guard *unixGuard, cmd *exec.Cmd) { guard.relay(cmd, syscall.SIGINT) }},
		"a passed-on SIGHUP":  {syscall.SIGHUP, func(guard *unixGuard, cmd *exec.Cmd) { guard.relay(cmd, syscall.SIGHUP) }},
		"a passed-on SIGTERM": {syscall.SIGTERM, func(guard *unixGuard, cmd *exec.Cmd) { guard.relay(cmd, syscall.SIGTERM) }},
	}
	for who, program := range programs {
		for how, request := range requests {
			t.Run(who+"/"+how, func(t *testing.T) {
				t.Parallel()
				pidFile := filepath.Join(t.TempDir(), "program.pid")
				raw, err := newRunGuard(ProcessPriorityNormal)
				testutil.FailErr(t, "newRunGuard", err)
				guard := raw.(*unixGuard)
				cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "/bin/bash", "-c", program.script, pidFile)
				guard.configure(cmd)
				signals := recordSignals(&guard.ops.sessionOps)
				guard.ops.signalGroup = signals.group(guard.ops.signalGroup)
				if program.late {
					deliver, leader := guard.ops.signalProcess, 0
					guard.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
						err := deliver(inc, sig)
						if leader == 0 {
							leader = inc.PID
							waitForPIDFile(t, pidFile)
						}
						return err
					}
				}
				testutil.FailErr(t, "start", cmd.Start())
				testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
				if program.late {
					testutil.WaitFor(t, "the shell is ready", func() bool { _, err := os.Stat(pidFile + ".ready"); return err == nil })
				} else {
					started, ok := osprocess.IncarnationOf(waitForPIDFile(t, pidFile))
					if !ok {
						t.Fatal("the program ended at once")
					}
					// Only then can the request be told apart from the program's start.
					testutil.WaitFor(t, "the clock moves on", func() bool { return osprocess.StartNow() > started.Start })
					if program.missed {
						hideOnce(&guard.ops.sessionOps, started)
					}
				}
				request.send(guard, cmd)
				pid := waitForPIDFile(t, pidFile)
				guard.kill(cmd)
				_ = guard.wait(cmd)
				testutil.FailErr(t, "settle", guard.release())
				heard := slices.DeleteFunc(signals.to(pid), func(sig syscall.Signal) bool { return sig != request.sig })
				want := 1
				if program.late {
					want = 0
				}
				if len(heard) != want {
					t.Errorf("the program was sent %v, want %d of %v", heard, want, request.sig)
				}
			})
		}
	}
}

// hideOnce leaves inc out of the next listing, as a listing can that is read while
// inc is being started.
func hideOnce(ops *sessionOps, inc osprocess.Incarnation) {
	members, hidden := ops.sessionMembers, false
	ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
		listed, err := members(sid)
		if !hidden {
			hidden = true
			listed = slices.DeleteFunc(listed, func(member osprocess.Incarnation) bool { return member == inc })
		}
		return listed, err
	}
}

// The stages of a pipeline are asked at the same time, so that one whose listing
// takes long does not keep the others from the request.
func TestTheStagesOfAPipelineAreAskedTogether(t *testing.T) {
	stages := make([]wiredStage, 2)
	asked := make(chan struct{}, len(stages))
	everyone := make(chan struct{})
	for i := range stages {
		raw, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		guard := raw.(*unixGuard)
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sleep", "30")
		guard.configure(cmd)
		members := guard.ops.sessionMembers
		testutil.FailErr(t, "start", cmd.Start())
		testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
		var first sync.Once
		guard.ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
			first.Do(func() { asked <- struct{}{}; <-everyone })
			return members(sid)
		}
		stages[i] = wiredStage{cmd: cmd, guard: guard}
	}
	stopped := make(chan struct{})
	go func() { terminateWired(stages); close(stopped) }()
	limit := time.After(20 * time.Second)
	for range stages {
		select {
		case <-asked:
		case <-limit:
			t.Error("a stage waits for the request until another one has it")
		}
	}
	close(everyone)
	testutil.AwaitClosed(t, "the stop returns", stopped)
	for _, stage := range stages {
		_ = stage.guard.wait(stage.cmd)
		testutil.FailErr(t, "settle", stage.guard.release())
	}
}

// A command that has been collected has given its ID away, also before the guard
// is told: nobody who has that ID now is signalled.
func TestAStopSparesWhoeverGotTheIDOfACollectedCommand(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(fmt.Sprintf("collected during the look %t", during), func(t *testing.T) {
			raw, err := newRunGuard(ProcessPriorityNormal)
			testutil.FailErr(t, "newRunGuard", err)
			guard := raw.(*unixGuard)
			cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "true")
			guard.configure(cmd)
			guard.ops.incarnationOf = func(int) (osprocess.Incarnation, bool) { return osprocess.Incarnation{}, false }
			signals := recordSignals(&guard.ops.sessionOps)
			guard.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
				signals.note(inc.PID, sig)
				return nil
			}
			guard.ops.signalGroup = guard.ops.signalProcess
			testutil.FailErr(t, "start", cmd.Start())
			testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
			collect := func() { _ = cmd.Wait() }
			if !during {
				collect()
			}
			var once sync.Once
			guard.ops.incarnationOf = func(pid int) (osprocess.Incarnation, bool) {
				if during {
					once.Do(collect)
				}
				return osprocess.Incarnation{PID: pid, Start: 1}, true
			}
			guard.terminate(cmd)
			guard.kill(cmd)
			if got := signals.to(cmd.Process.Pid); len(got) > 0 {
				t.Errorf("the process that got the command's ID was sent %v", got)
			}
		})
	}
}

// A command that could not be identified at first is identified by the next stop.
func TestAStopReachesACommandThatWasNotIdentifiedAtFirst(t *testing.T) {
	raw, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	guard := raw.(*unixGuard)
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sleep", "30")
	guard.configure(cmd)
	identify, members := guard.ops.incarnationOf, guard.ops.sessionMembers
	listed := make(chan struct{})
	guard.ops.awaitExit = func(int) bool { return false }
	guard.ops.incarnationOf = func(pid int) (osprocess.Incarnation, bool) {
		select {
		case <-listed:
			return identify(pid)
		default:
			return osprocess.Incarnation{}, false
		}
	}
	closeListed := sync.OnceFunc(func() { close(listed) })
	guard.ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
		defer closeListed()
		return members(sid)
	}
	testutil.FailErr(t, "start", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	settled := make(chan struct{})
	go func() { _ = guard.wait(cmd); close(settled) }()
	t.Cleanup(func() { _ = syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); <-settled })
	testutil.AwaitClosed(t, "the guard lists the session", listed)
	guard.terminate(cmd)
	testutil.AwaitClosed(t, "the command ends", settled)
	testutil.FailErr(t, "release", guard.release())
}
