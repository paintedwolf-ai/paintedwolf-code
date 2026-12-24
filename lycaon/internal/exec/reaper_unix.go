//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/installbinding"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/workcount"
	"golang.org/x/sys/unix"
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
// once the engine is gone, kills each entry whose process or session member
// matches its registered incarnation, then removes each directory still tracked.
func RunReaper(in io.Reader) int {
	// Only the engine's exit ends reaping, so stray signals are ignored.
	signal.Ignore(syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM)
	closeInheritedDescriptors()
	reap(in)
	return 0
}

// closeInheritedDescriptors drops what the engine's own parent left open
// without close-on-exec; the runtime marks every descriptor it opens, so only
// those strays lack it. Standard streams stay.
func closeInheritedDescriptors() {
	var limit unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &limit) != nil {
		limit.Cur = 0
	}
	for _, fd := range inheritedDescriptorCandidates(listDescriptorDir, limit.Cur) {
		closeInheritedDescriptor(fd)
	}
}

// descriptorDirs list open descriptors; Linux may expose only the second.
var descriptorDirs = []string{"/dev/fd", "/proc/self/fd"}

// maxDescriptorProbe bounds the blind scan when no descriptor directory is
// readable, so a huge RLIMIT_NOFILE cannot delay reaping.
const maxDescriptorProbe = 1 << 16

func listDescriptorDir(path string) ([]string, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	names, readErr := dir.Readdirnames(-1)
	return names, errors.Join(readErr, dir.Close())
}

// inheritedDescriptorCandidates lists descriptors above the standard streams
// from the first readable descriptor directory, or probes up to the smaller of
// the soft limit and maxDescriptorProbe.
func inheritedDescriptorCandidates(list func(string) ([]string, error), softLimit uint64) []int {
	for _, path := range descriptorDirs {
		names, err := list(path)
		if err != nil {
			continue
		}
		var fds []int
		for _, name := range names {
			if fd, err := strconv.Atoi(name); err == nil && fd > 2 {
				fds = append(fds, fd)
			}
		}
		return fds
	}
	bound := min(softLimit, maxDescriptorProbe)
	var fds []int
	for fd := uint64(3); fd < bound; fd++ {
		fds = append(fds, int(fd))
	}
	return fds
}

func closeInheritedDescriptor(fd int) {
	if flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0); err == nil && flags&unix.FD_CLOEXEC == 0 {
		_ = unix.Close(fd)
	}
}

// reap blocks until in closes, then kills what is still tracked and removes
// tracked directories once the killed processes are gone.
func reap(in io.Reader) {
	reapWithOps(in, defaultReaperOps())
}

func reapWithOps(in io.Reader, ops reaperOps) {
	entries := readReaperEntriesWithOps(in, ops)
	var killed []osprocess.Incarnation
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
				if ops.signalProcess(inc, syscall.SIGKILL) == nil {
					killed = appendIncarnation(killed, inc)
				}
			}
		case reaperSupervisor:
			if ops.incarnationAlive(entry.leader) && signalSupervisor(entry.leader.PID, entry.leader.Start, true) {
				killed = appendIncarnation(killed, entry.leader)
			}
		case reaperProcess:
			if ops.signalProcess(entry.leader, syscall.SIGKILL) == nil {
				killed = appendIncarnation(killed, entry.leader)
			}
		case reaperGroup:
			var complete bool
			killed, complete = reapGroupEntry(entry, ops, killed)
			unaccounted = unaccounted || !complete
		}
	}
	// A process nobody could identify may still use any of them. What stays is
	// removed once this boot has ended (RemoveEndedWork).
	if unaccounted || (len(dirs) == 0 && len(marks) == 0) {
		return
	}
	awaitSignalledGone(killed, ops.incarnationAlive, reaperDrainTimeout)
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

// reapGroupEntry kills a group and reports whether it knew every member.
func reapGroupEntry(entry *reaperEntry, ops reaperOps, killed []osprocess.Incarnation) ([]osprocess.Incarnation, bool) {
	targets, complete := groupSurvivors(entry, ops)
	if ops.incarnationAlive(entry.leader) {
		if ops.signalGroup(entry.leader, syscall.SIGKILL) == nil {
			killed = appendIncarnation(killed, entry.leader)
		}
		if ops.signalProcess(entry.leader, syscall.SIGKILL) == nil {
			killed = appendIncarnation(killed, entry.leader)
		}
	}
	for _, member := range targets {
		if ops.signalSessionMember(member, entry.leader.PID, syscall.SIGKILL) == nil {
			killed = appendIncarnation(killed, member)
		}
	}
	return killed, complete
}

// awaitSignalledGone waits, within one shared bound, until no killed process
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
