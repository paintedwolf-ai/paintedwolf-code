//go:build unix

package exec

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/installbinding"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/workcount"
)

// reaperWriteTimeout bounds a registration so a stalled companion never blocks a launch.
const reaperWriteTimeout = time.Second

var reaper struct {
	mu   sync.Mutex
	pipe *os.File
	cmd  *exec.Cmd
}

func init() {
	if len(os.Args) > 1 && os.Args[1] == ReaperCommand {
		os.Exit(RunReaper(os.Stdin))
	}
}

// StartReaper launches the companion that kills every tracked child once this
// process exits by any path, SIGKILL included; macOS has no parent-death signal.
// Only this process holds the pipe's close-on-exec write end, so the kernel
// closing it at exit is the trigger. The companion leads its own process group,
// out of reach of signals sent to the engine's group.
func StartReaper(name string, args ...string) error {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	return startReaperLocked(name, args...)
}

func ensureReaper() error {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	if reaper.pipe != nil {
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("reaper executable: %w", err)
	}
	return startReaperLocked(self, ReaperCommand)
}

func startReaperLocked(name string, args ...string) error {
	if err := installbinding.Verify(name); err != nil {
		return err
	}
	read, write, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("reaper pipe: %w", err)
	}
	cmd := exec.CommandContext(context.Background(), name, args...) //nolint:gosec // G204 — the engine's own executable; the reaper outlives every request
	cmd.Stdin = read
	// The companion outlives the engine, so it takes along only the roots its
	// directory entries must lie in.
	cmd.Env = reaperChildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = read.Close()
		_ = write.Close()
		return fmt.Errorf("start reaper: %w", err)
	}
	_ = read.Close()

	previous := reaper.pipe
	previousCmd := reaper.cmd
	reaper.pipe = write
	reaper.cmd = cmd
	// The mark lives exactly as long as the companion that sweeps and removes it.
	if dir, err := sandboxmark.Enable(); err != nil {
		slog.Warn("sandbox mark unavailable; a detached command descendant can outlive the engine", "err", err)
	} else if dir != "" {
		_, _ = write.WriteString(string([]byte{'+', reaperMark}) + dir + "\n")
	}
	if previous != nil {
		_ = previous.Close()
		if previousCmd != nil {
			_ = previousCmd.Wait()
		}
	}
	return nil
}

// reaperChildEnv builds the minimal environment the companion needs to validate
// tracked temp and action-work directories without inheriting parent secrets.
func reaperChildEnv() []string {
	env := []string{}
	for _, key := range []string{"TMPDIR", "HOME", configdir.EnvConfigDir, configdir.EnvDev} {
		if value, ok := os.LookupEnv(key); ok && value != "" {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func track(kind byte, payload string) func() {
	return trackWithRemovePayload(kind, payload, payload)
}

func trackWithRemovePayload(kind byte, addPayload, removePayload string) func() {
	if !sendReaper('+', kind, addPayload) {
		return func() {}
	}
	var once sync.Once
	return func() { once.Do(func() { sendReaper('-', kind, removePayload) }) }
}

func sendReaper(op, kind byte, payload string) bool {
	reaper.mu.Lock()
	defer reaper.mu.Unlock()
	if reaper.pipe == nil {
		return false
	}
	_ = reaper.pipe.SetWriteDeadline(time.Now().Add(reaperWriteTimeout))
	if _, err := reaper.pipe.WriteString(string([]byte{op, kind}) + payload + "\n"); err != nil {
		slog.Warn("process reaper unavailable; engine children can outlive an abrupt exit", "err", err)
		_ = reaper.pipe.Close()
		if reaper.cmd != nil {
			_ = reaper.cmd.Wait()
		}
		reaper.pipe = nil
		reaper.cmd = nil
		return false
	}
	return true
}

// reaperDrainTimeout bounds the wait for killed processes to exit before the
// directories they may still be writing are removed.
const reaperDrainTimeout = 5 * time.Second

// RunReaper is the companion's main loop. It records what the engine tracks and,
// once the engine is gone, ends each entry whose process or session member
// matches its registered incarnation (SIGTERM, TerminateGrace, then SIGKILL for
// survivors), then removes each directory and mark still tracked.
func RunReaper(in io.Reader) int {
	// Only the engine's exit ends reaping, so stray signals are ignored.
	signal.Ignore(syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM)
	descriptors.CloseInherited()
	reap(in)
	return 0
}

// reap blocks until in closes, then ends what is still tracked and removes
// tracked directories and marks once the processes are gone.
func reap(in io.Reader) {
	reapWithOps(in, defaultReaperOps())
}

type trackedReaperGroup struct {
	entry   *reaperEntry
	members []osprocess.Incarnation
}

func reapWithOps(in io.Reader, ops reaperOps) {
	entries := readReaperEntriesWithOps(in, ops)
	var targets, supervisors []osprocess.Incarnation
	var groups []trackedReaperGroup
	var dirs, marks []string
	unaccounted := false
	for _, entry := range entries {
		switch entry.kind {
		case reaperDir:
			dirs = append(dirs, entry.path)
		case reaperMark:
			marks = append(marks, entry.path)
			marked, err := ops.markedProcesses(entry.path)
			unaccounted = unaccounted || err != nil
			for _, inc := range marked {
				if ops.signalProcess(inc, syscall.SIGTERM) == nil {
					targets = appendIncarnation(targets, inc)
				}
			}
		case reaperSupervisor:
			if ops.incarnationAlive(entry.leader) && signalSupervisor(entry.leader.PID, entry.leader.Start, false) {
				supervisors = appendIncarnation(supervisors, entry.leader)
				targets = appendIncarnation(targets, entry.leader)
			}
		case reaperProcess:
			if ops.signalProcess(entry.leader, syscall.SIGTERM) == nil {
				targets = appendIncarnation(targets, entry.leader)
			}
		case reaperGroup:
			members, complete := groupSurvivors(entry, ops)
			unaccounted = unaccounted || !complete
			targets = signalGroupEntry(entry, members, ops, syscall.SIGTERM, targets)
			groups = append(groups, trackedReaperGroup{entry: entry, members: members})
		}
	}
	if len(targets) > 0 && ops.grace > 0 {
		awaitSignalledGone(targets, ops.incarnationAlive, ops.grace)
	}
	var escalated []osprocess.Incarnation
	for _, sup := range supervisors {
		if ops.incarnationAlive(sup) && signalSupervisor(sup.PID, sup.Start, true) {
			escalated = appendIncarnation(escalated, sup)
		}
	}
	for _, g := range groups {
		if groupAlive(g.entry, g.members, ops.incarnationAlive) {
			escalated = signalGroupEntry(g.entry, g.members, ops, syscall.SIGKILL, escalated)
		}
	}
	for _, inc := range targets {
		if slices.Contains(supervisors, inc) || slices.Contains(escalated, inc) || !ops.incarnationAlive(inc) {
			continue
		}
		if ops.signalProcess(inc, syscall.SIGKILL) == nil {
			escalated = appendIncarnation(escalated, inc)
		}
	}
	// A process nobody could identify may still use any of them. What stays is
	// removed once this boot has ended (RemoveEndedWork).
	if unaccounted || (len(dirs) == 0 && len(marks) == 0) {
		return
	}
	awaitSignalledGone(escalated, ops.incarnationAlive, reaperDrainTimeout)
	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
	for _, mark := range marks {
		sandboxmark.Remove(mark)
	}
}

// sessionEnded reports whether a session whose known members are all gone is
// proven to hold no other. Its ID is not reused while a member remains.
func sessionEnded(leader osprocess.Incarnation, table processTable) bool {
	if inc, alive := table.incarnationOf(leader.PID); alive && leader.Start > 0 && inc.Start != leader.Start {
		return true
	}
	pids, status := table.sessionMembers(leader.PID)
	return status == osprocess.SessionListingComplete &&
		!slices.ContainsFunc(pids, func(pid int) bool { return pid != leader.PID })
}

// groupSurvivors returns the known and discovered members of a group's session
// and whether a scan accounted for all of them.
func groupSurvivors(entry *reaperEntry, ops reaperOps) ([]osprocess.Incarnation, bool) {
	survivors := append([]osprocess.Incarnation(nil), entry.members...)
	for range reapedStopMaxPasses {
		witness, alive := aliveWitness(append([]osprocess.Incarnation{entry.leader}, survivors...), ops.incarnationAlive)
		if !alive {
			if sessionEnded(entry.leader, ops.processTable) {
				return survivors, true
			}
			ops.stopPoll(reapedStopPollStep)
			continue
		}
		members, outcome := scanSession(entry.leader.PID, witness, ops.processTable)
		for _, inc := range members {
			survivors = appendIncarnation(survivors, inc)
		}
		if outcome == scanValid {
			return survivors, true
		}
		ops.stopPoll(reapedStopPollStep)
	}
	return survivors, false
}

// signalGroupEntry delivers sig to a group's leader and known members,
// returning the updated list of signalled incarnations.
func signalGroupEntry(entry *reaperEntry, members []osprocess.Incarnation, ops reaperOps, sig syscall.Signal, signalled []osprocess.Incarnation) []osprocess.Incarnation {
	if ops.incarnationAlive(entry.leader) {
		if ops.signalGroup(entry.leader, sig) == nil {
			signalled = appendIncarnation(signalled, entry.leader)
		}
		if ops.signalProcess(entry.leader, sig) == nil {
			signalled = appendIncarnation(signalled, entry.leader)
		}
	}
	for _, member := range members {
		if ops.signalProcess(member, sig) == nil {
			signalled = appendIncarnation(signalled, member)
		}
	}
	return signalled
}

func groupAlive(entry *reaperEntry, members []osprocess.Incarnation, alive func(osprocess.Incarnation) bool) bool {
	if alive(entry.leader) {
		return true
	}
	for _, member := range members {
		if alive(member) {
			return true
		}
	}
	return false
}

// awaitSignalledGone waits, within one shared bound, until no signalled process
// incarnation remains alive.
func awaitSignalledGone(targets []osprocess.Incarnation, alive func(osprocess.Incarnation) bool, within time.Duration) {
	deadline := time.Now().Add(within)
	for _, target := range targets {
		for alive(target) && time.Now().Before(deadline) {
			workcount.Polled(context.Background(), "exec.awaitSignalledGone")
			time.Sleep(20 * time.Millisecond)
		}
	}
}
