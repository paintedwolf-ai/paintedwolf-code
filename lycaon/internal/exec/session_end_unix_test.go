//go:build unix

package exec

import (
	"context"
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

// startingMember is a member of a stopped session that ignores SIGTERM and
// starts another program after each listing of the session, until it is
// signalled in a way it cannot ignore. That is the moment a single listing
// misses: the program exists before the signals and is not in the list.
type startingMember struct {
	t       *testing.T
	pid     int
	dir     string
	stopped bool
	started []int
	killed  map[int]bool
}

// sessionScript runs a member in a group of its own; the leader then runs rest.
func (m *startingMember) sessionScript(rest string) string {
	member := filepath.Join(m.dir, "member.sh")
	testutil.FailErr(m.t, "create request pipe", syscall.Mkfifo(filepath.Join(m.dir, "requests"), 0o600))
	testutil.FailErr(m.t, "write member", os.WriteFile(member, []byte(`trap '' TERM
cd "$1"
exec 3<>requests
echo $$ > member.tmp && mv member.tmp member.pid
while read -r name <&3; do
	sleep 30 3<&- &
	echo $! > "$name.tmp" && mv "$name.tmp" "$name"
done
`), 0o600))
	return fmt.Sprintf("set -m; sh %s %s & %s", strconv.Quote(member), strconv.Quote(m.dir), rest)
}

func (m *startingMember) ready() {
	m.pid = waitForPIDFile(m.t, filepath.Join(m.dir, "member.pid"))
}

// members lists the session, then lets the member start one more program.
func (m *startingMember) members(list func(int) ([]osprocess.Incarnation, error)) func(int) ([]osprocess.Incarnation, error) {
	return func(sid int) ([]osprocess.Incarnation, error) {
		found, err := list(sid)
		if !m.stopped && osprocess.Alive(m.pid) {
			name := fmt.Sprintf("started-%d", len(m.started))
			requests, err := os.OpenFile(filepath.Join(m.dir, "requests"), os.O_WRONLY, 0)
			testutil.FailErr(m.t, "open request pipe", err)
			_, err = requests.WriteString(name + "\n")
			testutil.FailErr(m.t, "ask for another program", err)
			testutil.FailErr(m.t, "close request pipe", requests.Close())
			m.started = append(m.started, waitForPIDFile(m.t, filepath.Join(m.dir, name)))
		}
		return found, err
	}
}

func (m *startingMember) signal(deliver func(osprocess.Incarnation, syscall.Signal) error) func(osprocess.Incarnation, syscall.Signal) error {
	return func(inc osprocess.Incarnation, sig syscall.Signal) error {
		if inc.PID == m.pid && sig != syscall.SIGTERM {
			m.stopped = sig != syscall.SIGCONT
		}
		err := deliver(inc, sig)
		if err == nil && sig == syscall.SIGKILL {
			m.killed[inc.PID] = true
		}
		return err
	}
}

// requireNothingLeft runs once the stop has returned: a program that got no kill
// by then never will.
func (m *startingMember) requireNothingLeft() {
	m.t.Helper()
	if len(m.started) == 0 {
		m.t.Fatal("the member started no program between a listing and its signals")
	}
	for _, pid := range append([]int{m.pid}, m.started...) {
		if !m.killed[pid] {
			m.t.Fatalf("process %d of the stopped session was left running", pid)
		}
		waitForProcessGone(m.t, pid)
	}
}

func newStartingMember(t *testing.T) *startingMember {
	member := &startingMember{t: t, dir: t.TempDir(), killed: map[int]bool{}}
	t.Cleanup(func() {
		for _, pid := range append([]int{member.pid}, member.started...) {
			if pid > 0 {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	})
	return member
}

// endGraceWithLeader closes the time to exit as soon as the leader has exited,
// or at once if it already had.
func endGraceWithLeader(guard *unixGuard) {
	var end func()
	exited := false
	awaitExit := guard.ops.awaitExit
	guard.ops.awaitExit = func(pid int) bool {
		observed := awaitExit(pid)
		guard.mu.Lock()
		defer guard.mu.Unlock()
		if exited = true; end != nil {
			go end()
		}
		return observed
	}
	// The guard holds its lock when it arms the end of the grace.
	guard.ops.afterFunc = func(_ time.Duration, fn func()) func() bool {
		if end = fn; exited {
			go end()
		}
		return func() bool { return true }
	}
}

// keepJobsOutOfTheGroupSignal lets the group signal reach the leader alone. Some
// shells start a job in a process group of its own and some do not; the tests
// need the guard to reach every job by itself.
func keepJobsOutOfTheGroupSignal(guard *unixGuard) {
	guard.ops.signalGroup = procsignal.Signal
}

// signalRecord keeps the signals sent to each process.
type signalRecord struct {
	mu   sync.Mutex
	sent map[int][]syscall.Signal
}

func recordSignals(ops *sessionOps) *signalRecord {
	record := &signalRecord{sent: map[int][]syscall.Signal{}}
	deliver := ops.signalProcess
	ops.signalProcess = func(inc osprocess.Incarnation, sig syscall.Signal) error {
		record.note(inc.PID, sig)
		return deliver(inc, sig)
	}
	return record
}

func (r *signalRecord) note(pid int, sig syscall.Signal) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent[pid] = append(r.sent[pid], sig)
}

// group keeps a group's signal for each process that is in the group.
func (r *signalRecord) group(deliver func(osprocess.Incarnation, syscall.Signal) error) func(osprocess.Incarnation, syscall.Signal) error {
	return func(leader osprocess.Incarnation, sig syscall.Signal) error {
		members, _ := osprocess.SessionMembers(leader.PID)
		for _, inc := range members {
			if group, err := syscall.Getpgid(inc.PID); err == nil && group == leader.PID {
				r.note(inc.PID, sig)
			}
		}
		return deliver(leader, sig)
	}
}

func (r *signalRecord) to(pid int) []syscall.Signal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.sent[pid])
}

// trackedGroup is what the engine told its companion about a session.
func trackedGroup(leader osprocess.Incarnation, members ...osprocess.Incarnation) string {
	lines := fmt.Sprintf("+g%d:%d\n", leader.PID, leader.Start)
	for _, member := range members {
		lines += fmt.Sprintf("+m%d:%d:%d\n", leader.PID, member.PID, member.Start)
	}
	return lines
}

func TestStoppedCommandLeavesNoProgramStartedWhileItIsSignalled(t *testing.T) {
	start := func(t *testing.T, rest string) (*startingMember, *unixGuard, *exec.Cmd) {
		member := newStartingMember(t)
		raw, err := newRunGuard(ProcessPriorityNormal)
		testutil.FailErr(t, "newRunGuard", err)
		guard := raw.(*unixGuard)
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sh", "-c", member.sessionScript(rest))
		guard.configure(cmd)
		testutil.FailErr(t, "start leader", cmd.Start())
		testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
		member.ready()
		guard.ops.sessionMembers = member.members(guard.ops.sessionMembers)
		guard.ops.signalProcess = member.signal(guard.ops.signalProcess)
		keepJobsOutOfTheGroupSignal(guard)
		endGraceWithLeader(guard)
		return member, guard, cmd
	}
	t.Run("while the leader runs", func(t *testing.T) {
		member, guard, cmd := start(t, "wait")
		guard.terminate(cmd)
		_ = guard.wait(cmd)
		guard.release()
		member.requireNothingLeft()
	})
	t.Run("after the leader ended", func(t *testing.T) {
		member, guard, cmd := start(t, "exit 0")
		testutil.FailErr(t, "guard wait", guard.wait(cmd))
		guard.terminate(cmd)
		guard.release()
		member.requireNothingLeft()
	})
}

// The leader can exit before the guard records it, and its session lives on.
func TestStoppedCommandEndsASessionWhoseLeaderExitedAtOnce(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	raw, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	guard := raw.(*unixGuard)
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sh", "-c",
		fmt.Sprintf("sleep 30 & echo $! > %s", strconv.Quote(pidFile)))
	signals := recordSignals(&guard.ops.sessionOps)
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	job := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(job, syscall.SIGKILL) })
	if !osprocess.AwaitExit(cmd.Process.Pid) {
		t.Fatal("leader exit not observed")
	}
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	guard.terminate(cmd)
	_ = guard.wait(cmd)
	guard.release()
	if len(signals.to(job)) == 0 {
		t.Fatalf("process %d of the stopped session was left running", job)
	}
	waitForProcessGone(t, job)
}

// A command that ends by itself is listed until a listing succeeds, before its
// leader is collected and the session's ID proves nothing any more.
func TestAFailedListingIsNotAnEmptyOne(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	raw, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	guard := raw.(*unixGuard)
	list, failures := guard.ops.sessionMembers, 3
	guard.ops.sessionMembers = func(sid int) ([]osprocess.Incarnation, error) {
		if failures > 0 {
			failures--
			return nil, syscall.EMFILE
		}
		return list(sid)
	}
	cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sh", "-c",
		fmt.Sprintf("sleep 30 & echo $! > %s", strconv.Quote(pidFile)))
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	job := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(job, syscall.SIGKILL) })
	testutil.FailErr(t, "guard wait", guard.wait(cmd))
	guard.kill(cmd)
	testutil.FailErr(t, "stop what the command left", guard.release())
	waitForProcessGone(t, job)
}

func TestReaperLeavesNoProgramStartedWhileItSignals(t *testing.T) {
	for _, test := range []struct {
		name, rest string
		limit      time.Duration
	}{
		{"the leader runs", "wait", sessionEndLimit},
		{"the leader ended", "exit 0", sessionEndLimit},
		{"no time is left", "wait", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			rest := test.rest
			member := newStartingMember(t)
			cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sh", "-c", member.sessionScript(rest))
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			testutil.FailErr(t, "start leader", cmd.Start())
			ended := make(chan struct{})
			leader, ok := osprocess.IncarnationOf(cmd.Process.Pid)
			if !ok {
				t.Fatal("leader incarnation unreadable")
			}
			member.ready()
			memberInc, ok := osprocess.IncarnationOf(member.pid)
			if !ok {
				t.Fatal("member incarnation unreadable")
			}
			go func() { _ = cmd.Wait(); close(ended) }()
			if rest != "wait" {
				testutil.AwaitClosed(t, "the leader exits", ended)
			}
			ops := defaultReaperOps()
			ops.endLimit = test.limit
			ops.sessionMembers = member.members(ops.sessionMembers)
			ops.signalProcess = member.signal(ops.signalProcess)
			reapWithOps(strings.NewReader(trackedGroup(leader, memberInc)), ops)
			member.requireNothingLeft()
			testutil.AwaitClosed(t, "the leader exits", ended)
		})
	}
}
