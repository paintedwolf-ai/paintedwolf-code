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

// reaperDrainTimeout bounds the wait for killed processes to exit. Directories
// they may still be writing go only when all of them have ended.
const reaperDrainTimeout = 5 * time.Second

// RunReaper is the companion's main loop. It records what the engine tracks and,
// once the engine is gone, kills each entry whose process or session member
// matches its registered incarnation, then removes each directory still tracked
// if all of them are proven to have ended.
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
// tracked directories once the killed processes have ended.
func reap(in io.Reader) {
	reapWithOps(in, defaultReaperOps())
}

func reapWithOps(in io.Reader, ops reaperOps) {
	var dirs, marks []string
	var sessions []*sessionEnd
	// Each look says why something that was tracked may still use a directory.
	var looks []func() error
	for _, entry := range readReaperEntriesWithOps(in, ops) {
		switch entry.kind {
		case reaperDir:
			dirs = append(dirs, entry.path)
		case reaperMark:
			marks = append(marks, entry.path)
			looks = append(looks, func() error { return ops.killMarked(sandboxmark.At(entry.path)) })
		case reaperSupervisor:
			looks = append(looks, ops.askSupervisor(entry.leader))
		case reaperProcess:
			_ = ops.signalProcess(entry.leader, syscall.SIGKILL)
			looks = append(looks, func() error {
				if ops.phase(entry.leader).MayRun() {
					return fmt.Errorf("process %d may still run", entry.leader.PID)
				}
				return nil
			})
		case reaperGroup:
			known := append([]osprocess.Incarnation{entry.leader}, entry.members...)
			end := ops.newSessionEnd(entry.leader, false, known)
			sessions, looks = append(sessions, end), append(looks, end.lookAgain)
		}
	}
	if len(sessions) > 0 {
		_ = sessions[0].run(sessions[1:]...) // lookAgain has the last word on each
	}
	if err := awaitEnd(looks, ops.drainLimit); err != nil {
		// Nobody is left to tell, and what still runs may use any of the directories.
		slog.Warn("the engine's companion could not end every program and keeps their directories", "err", err)
		return
	}
	for _, dir := range dirs {
		_ = os.RemoveAll(dir)
	}
	for _, mark := range marks {
		sandboxmark.Remove(mark)
	}
}

// askSupervisor asks a supervisor to end its command and returns the look that
// says why it may not have. It ends the programs below it by itself and stays until
// the kernel knows none of them any more. Should it have been gone before, only a
// listing of its session shows who is left, except programs that started a session
// of their own.
func (ops reaperOps) askSupervisor(leader osprocess.Incarnation) func() error {
	asked := ops.signalSupervisor(leader, true)
	end := ops.newSessionEnd(leader, false, []osprocess.Incarnation{leader})
	return func() error {
		err := end.lookAgain()
		if err == nil && !asked {
			err = ops.everyoneListed()
		}
		return err
	}
}

// killMarked kills what runs under mark. A child can start before its parent's
// kill arrives, so only a search that finds nobody is the end.
func (ops reaperOps) killMarked(mark sandboxmark.Launch) error {
	marked, err := ops.markedProcesses(mark)
	for _, inc := range marked {
		_ = ops.signalProcess(inc, syscall.SIGKILL)
	}
	if len(marked) > 0 {
		return errors.Join(fmt.Errorf("%d processes ran under sandbox mark %s", len(marked), mark.Path()), err)
	}
	return err
}

// awaitEnd repeats the looks, within one shared bound, until none has anything
// to report, and returns what the last ones reported.
func awaitEnd(looks []func() error, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		var left []error
		looks = slices.DeleteFunc(looks, func(look func() error) bool {
			err := look()
			if err != nil {
				left = append(left, err)
			}
			return err == nil
		})
		if len(looks) == 0 || time.Now().After(deadline) {
			return errors.Join(left...)
		}
		workcount.Polled(context.Background(), "exec.awaitEnd")
		time.Sleep(20 * time.Millisecond)
	}
}
