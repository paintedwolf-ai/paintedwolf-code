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

// A process can appear under a mark, a session and its own registration.
// Collect all identities before signalling so that a handler runs only once.
type reaperTargets struct {
	processes   []osprocess.Incarnation
	supervisors []osprocess.Incarnation
	groups      []*reaperEntry
	dirs, marks []string
}

func reapWithOps(in io.Reader, ops reaperOps) {
	var targets reaperTargets
	for _, entry := range readReaperEntriesWithOps(in, ops) {
		switch entry.kind {
		case reaperDir:
			targets.dirs = append(targets.dirs, entry.path)
		case reaperMark:
			targets.marks = append(targets.marks, entry.path)
		case reaperSupervisor:
			targets.supervisors = append(targets.supervisors, entry.leader)
			targets.processes = appendIncarnation(targets.processes, entry.leader)
		case reaperProcess:
			targets.processes = appendIncarnation(targets.processes, entry.leader)
		case reaperGroup:
			targets.groups = append(targets.groups, entry)
			targets.processes = appendIncarnation(targets.processes, entry.leader)
		}
	}
	complete := targets.discover(ops)
	targets.end(ops, false)
	if len(targets.processes) > 0 && ops.grace > 0 {
		awaitSignalledGone(targets.processes, ops.incarnationAlive, ops.grace)
	}
	// A child can appear between discovery and signal delivery. Follow new
	// identities within the same drain budget, even when no directory is held.
	deadline := time.Now().Add(reaperDrainTimeout)
	complete = targets.discover(ops) && complete
	for {
		known := len(targets.processes)
		targets.end(ops, true)
		if !awaitSignalledGone(targets.processes, ops.incarnationAlive, time.Until(deadline)) {
			return
		}
		complete = targets.discover(ops) && complete
		if len(targets.processes) == known {
			break
		}
		if !time.Now().Before(deadline) {
			return
		}
	}
	if !complete {
		return
	}
	for _, inc := range targets.processes {
		if !ops.ended(inc) {
			return
		}
	}
	for _, dir := range targets.dirs {
		_ = os.RemoveAll(dir)
	}
	for _, mark := range targets.marks {
		sandboxmark.Remove(mark)
	}
}

func (r *reaperTargets) discover(ops reaperOps) bool {
	complete := true
	for _, path := range r.marks {
		marked, err := ops.markedProcesses(path)
		complete = complete && err == nil
		for _, inc := range marked {
			r.processes = appendIncarnation(r.processes, inc)
		}
	}
	for _, entry := range r.groups {
		members, accounted := groupSurvivors(entry, ops)
		complete = complete && accounted
		entry.members = members
		for _, inc := range members {
			r.processes = appendIncarnation(r.processes, inc)
		}
	}
	return complete
}

func (r *reaperTargets) end(ops reaperOps, hard bool) {
	sig := syscall.SIGTERM
	if hard {
		sig = syscall.SIGKILL
		// A child can start between the last session scan and the kill.
		for _, entry := range r.groups {
			if ops.incarnationAlive(entry.leader) {
				_ = ops.signalGroup(entry.leader, sig)
			}
		}
	}
	for _, inc := range r.processes {
		if !ops.incarnationAlive(inc) {
			continue
		}
		if slices.Contains(r.supervisors, inc) {
			signalSupervisor(inc.PID, inc.Start, hard)
			continue
		}
		_ = ops.signalProcess(inc, sig)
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
		witness, alive := ops.sessionWitness(entry.leader.PID, append([]osprocess.Incarnation{entry.leader}, survivors...))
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

// awaitSignalledGone waits, within one shared bound, until no signalled process
// incarnation remains alive.
func awaitSignalledGone(targets []osprocess.Incarnation, alive func(osprocess.Incarnation) bool, within time.Duration) bool {
	deadline := time.Now().Add(within)
	for _, target := range targets {
		for alive(target) {
			if !time.Now().Before(deadline) {
				return false
			}
			workcount.Polled(context.Background(), "exec.awaitSignalledGone")
			time.Sleep(20 * time.Millisecond)
		}
	}
	return true
}
