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
	descriptors.CloseInherited()
	reap(in)
	return 0
}

// reap blocks until in closes, then kills what is still tracked and removes
// tracked directories once the killed processes have ended.
func reap(in io.Reader) {
	reapWithOps(in, defaultReaperOps())
}

func reapWithOps(in io.Reader, ops reaperOps) {
	var dirs, marks []string
	var sessions []*sessionEnd
	var processes, supervisors []osprocess.Incarnation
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
			supervisors = append(supervisors, entry.leader)
			looks = append(looks, ops.askSupervisor(entry.leader, false))
		case reaperProcess:
			processes = append(processes, entry.leader)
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
	ops.finishTogether(sessions, processes, supervisors, marks)
	for _, inc := range supervisors {
		if ops.phase(inc).MayRun() {
			ops.signalSupervisor(inc, true)
		}
	}
	for _, inc := range processes {
		if ops.phase(inc).MayRun() && !slices.Contains(supervisors, inc) {
			_ = ops.signalProcess(inc, syscall.SIGKILL)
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

// finishTogether gives every known program one chance to clean up. Take the
// listings before asking a leader to exit, while it can still reserve the
// session. A program named by several entries must hear only one request.
// The hard stop and final drain repeat the searches, including failed ones.
func (ops reaperOps) finishTogether(sessions []*sessionEnd, processes, supervisors []osprocess.Incarnation, marks []string) {
	if ops.grace <= 0 {
		return
	}
	deadline := time.Now().Add(ops.grace)
	// Asked while it runs, a leader could start one more program after its session
	// was listed and then end, and nothing would show whose program that is.
	halted := ops.haltKeepers(sessions, deadline)
	for _, end := range sessions {
		if keeper, kept := end.keeper(end.live()); kept {
			end.list(keeper)
		}
		for _, inc := range end.live() {
			processes = appendIncarnation(processes, inc)
		}
	}
	for _, path := range marks {
		marked, _ := ops.markedProcesses(sandboxmark.At(path))
		for _, inc := range marked {
			processes = appendIncarnation(processes, inc)
		}
	}
	for _, inc := range processes {
		if !slices.Contains(supervisors, inc) && ops.phase(inc).MayRun() {
			_ = ops.signalProcess(inc, syscall.SIGTERM)
		}
	}
	for _, keeper := range halted {
		_ = ops.signalProcess(keeper, syscall.SIGCONT) // it meets its request first
	}
	pending := slices.Concat(processes, supervisors)
	for time.Now().Before(deadline) && slices.ContainsFunc(pending, func(inc osprocess.Incarnation) bool {
		return ops.phase(inc).MayRun()
	}) {
		workcount.Polled(context.Background(), "exec.finishTogether")
		time.Sleep(sessionEndPoll)
	}
}

// haltKeepers stops the member that reserves each session, and returns those it
// stopped once they stand still or the time is over.
func (ops reaperOps) haltKeepers(sessions []*sessionEnd, deadline time.Time) []osprocess.Incarnation {
	var halted []osprocess.Incarnation
	for _, end := range sessions {
		if keeper, kept := end.keeper(end.live()); kept && ops.signalProcess(keeper, syscall.SIGSTOP) == nil {
			halted = append(halted, keeper)
		}
	}
	for time.Now().Before(deadline) && slices.ContainsFunc(halted, func(inc osprocess.Incarnation) bool {
		phase := ops.phase(inc)
		return phase.MayRun() && phase != osprocess.PhaseStopped
	}) {
		workcount.Polled(context.Background(), "exec.haltKeepers")
		time.Sleep(sessionEndPoll)
	}
	return halted
}

// askSupervisor asks a supervisor to end its command and returns the look that
// says why it may not have. It ends the programs below it by itself and stays until
// the kernel knows none of them any more. Should it have been gone before, only a
// listing of its session shows who is left, except programs that started a session
// of their own.
func (ops reaperOps) askSupervisor(leader osprocess.Incarnation, hard bool) func() error {
	asked := ops.signalSupervisor(leader, hard)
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
