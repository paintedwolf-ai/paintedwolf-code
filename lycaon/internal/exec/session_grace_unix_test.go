//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
	inc, ok := osprocess.IncarnationOf(waitForPIDFile(t, pidFile))
	if !ok {
		t.Fatal("child incarnation unreadable")
	}
	t.Cleanup(func() { _ = osprocess.Signal(inc, syscall.SIGKILL) })
	return guard, cmd, inc
}

const reportPID = "echo $$ > \"$1.tmp\" && mv \"$1.tmp\" \"$1\"\n"

// stopAndSettle ends a command the way its caller does: a running leader exits
// on the stop, an exited one was reaped before it.
func stopAndSettle(guard *unixGuard, cmd *exec.Cmd, leaderRuns bool) error {
	if leaderRuns {
		guard.terminate(cmd)
		err := guard.wait(cmd)
		guard.release()
		return err
	}
	err := guard.wait(cmd)
	guard.terminate(cmd)
	guard.release()
	return err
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
				if errors.Is(err, ErrStopIncomplete) {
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

// failingStops are the ways a stop can fail to end a child, or to find out.
var failingStops = map[string]struct {
	fail func(*unixGuard, osprocess.Incarnation)
	want error
}{
	"a program refuses the signal": {func(guard *unixGuard, child osprocess.Incarnation) {
		signalChild(guard, child, syscall.EPERM)
	}, syscall.EPERM},
	"a program does not end": {func(guard *unixGuard, child osprocess.Incarnation) {
		signalChild(guard, child, nil)
		guard.ops.endLimit = 0
	}, ErrStopIncomplete},
	"the process table cannot be read": {func(guard *unixGuard, _ osprocess.Incarnation) {
		guard.ops.sessionMembers = func(int) ([]osprocess.Incarnation, error) { return nil, syscall.EMFILE }
	}, syscall.EMFILE},
}

// signalChild answers signals to child without delivering them.
func signalChild(guard *unixGuard, child osprocess.Incarnation, answer error) {
	deliver := guard.ops.signalProcess
	guard.ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if inc == child {
			return answer
		}
		return deliver(inc, sig)
	}
}

func TestStopThatLeavesAProgramTellsItsCaller(t *testing.T) {
	for name, test := range failingStops {
		t.Run(name, func(t *testing.T) {
			start := func(t *testing.T) (*unixGuard, *exec.Cmd) {
				guard, cmd, child := startStoppable(t, reportPID+"exec sleep 30\n", "wait")
				test.fail(guard, child)
				endGraceWithLeader(guard)
				return guard, cmd
			}
			require := func(t *testing.T, err error) {
				t.Helper()
				if !errors.Is(err, ErrStopIncomplete) || !errors.Is(err, test.want) {
					t.Fatalf("stop reported %v, want ErrStopIncomplete with %v", err, test.want)
				}
			}
			t.Run("pipeline", func(t *testing.T) {
				guard, cmd := start(t)
				run := newSequenceRun([]Stage{{Name: "sh"}}, ExecOpts{Launch: HostLaunch("exec test")},
					callStreams{stdout: io.Discard, stderr: io.Discard}, nil, 0)
				files, err := openStageFiles(nil, run.stages)
				testutil.FailErr(t, "open stage files", err)
				run.live, run.liveFiles, run.skipped[0] = []wiredStage{{cmd: cmd, guard: guard, cleanup: func() {}}}, files, false
				run.terminate()
				run.waitGroup(t.Context(), run.groups[0])
				result, err := run.finalize(nil, false, DefaultMaxOutputBytes)
				require(t, err)
				if result.ExitCode != 128+int(syscall.SIGTERM) {
					t.Fatalf("exit code = %d, want the shell's own", result.ExitCode)
				}
				run.timeout = &TimeoutError{}
				_, err = run.finalize(nil, false, DefaultMaxOutputBytes)
				require(t, err)
				var timeout *TimeoutError
				if !errors.As(err, &timeout) {
					t.Fatalf("a timed-out command reported %v without its timeout", err)
				}
			})
			t.Run("process group", func(t *testing.T) {
				guard, cmd := start(t)
				group := &ProcessGroup{command: cmd, guard: guard, cleanup: func() {}, done: make(chan struct{})}
				group.Stop()
				require(t, group.Wait())
			})
			t.Run("terminal", func(t *testing.T) {
				guard, cmd := start(t)
				session := &ptySession{cmd: cmd, guard: guard}
				require(t, session.Close())
			})
		})
	}
}

// A shell that had exited is reaped before the stop, and with it goes the last
// chance to list its session.
func TestStopReportsASessionItCouldNotListInTime(t *testing.T) {
	guard, cmd, _ := startStoppable(t, reportPID+"exec sleep 30\n", "exit 0")
	guard.ops.sessionMembers = func(int) ([]osprocess.Incarnation, error) { return nil, syscall.EMFILE }
	endGraceWithLeader(guard)
	group := &ProcessGroup{command: cmd, guard: guard, cleanup: func() {}, done: make(chan struct{})}
	if err := group.Wait(); !errors.Is(err, ErrStopIncomplete) || !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("stop reported %v, want ErrStopIncomplete with %v", err, syscall.EMFILE)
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
			testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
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
