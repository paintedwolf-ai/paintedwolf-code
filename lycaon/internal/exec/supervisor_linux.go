//go:build linux

package exec

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/osprocess"
)

const supervisorCommand = "__command-supervisor"

var supervisorStarts sync.Map // *exec.Cmd -> *os.File
var supervisorPIDs sync.Map   // *exec.Cmd -> int

// beforeSupervisorSignals runs while a signal would still kill the supervisor
// before it reports launch; tests hold that window open.
var beforeSupervisorSignals = func() {}

type supervisorLaunchResult struct {
	Errno int `json:"errno"`
	PID   int `json:"pid,omitempty"`
}

// supervisorStart is the parent's view of one supervisor's startup report.
type supervisorStart struct {
	read, write *os.File
	target      string
}

func supervisorStartupError(cmd *exec.Cmd) error {
	value, ok := supervisorStarts.LoadAndDelete(cmd)
	if !ok {
		return nil
	}
	start := value.(supervisorStart)
	defer func() { _ = start.read.Close() }()
	_ = start.write.Close()
	var result supervisorLaunchResult
	if err := json.NewDecoder(start.read).Decode(&result); err != nil {
		return fmt.Errorf("command supervisor startup: %w", err)
	}
	if result.Errno != 0 {
		return &os.PathError{Op: "fork/exec", Path: start.target, Err: syscall.Errno(result.Errno)}
	}
	if result.PID > 0 {
		supervisorPIDs.Store(cmd, result.PID)
	}
	return nil
}

func peekSupervisorPID(cmd *exec.Cmd) int {
	if cmd == nil {
		return 0
	}
	if value, ok := supervisorPIDs.Load(cmd); ok {
		if pid, valid := value.(int); valid && pid > 0 {
			return pid
		}
	}
	return 0
}

func takeSupervisorPID(cmd *exec.Cmd) int {
	if cmd == nil {
		return 0
	}
	if value, ok := supervisorPIDs.LoadAndDelete(cmd); ok {
		if pid, valid := value.(int); valid && pid > 0 {
			return pid
		}
	}
	return 0
}

func init() {
	if len(os.Args) > 1 && os.Args[1] == supervisorCommand {
		os.Exit(runCommandSupervisor(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == relayCommand {
		os.Exit(runBrokerRelay(os.Args[2:]))
	}
}

// superviseCommand preserves the target's descriptors and adds an engine-lifetime pipe.
func superviseCommand(cmd *exec.Cmd, cleanup func(), priority ProcessPriority) (*exec.Cmd, func(), error) {
	unrelayCommand(cmd)
	self, err := os.Executable()
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	layout := inheritedFileLayout(cmd.ExtraFiles)
	if !validFileLayout(layout) {
		cleanup()
		return nil, nil, fmt.Errorf("command descriptor layout exceeds its transport bound")
	}
	read, write, err := os.Pipe()
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	statusRead, statusWrite, err := os.Pipe()
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		cleanup()
		return nil, nil, err
	}
	resolveRelayedProgram(cmd, protectedState())
	cmd.ExtraFiles = append(cmd.ExtraFiles, read, statusWrite)
	supervisorStarts.Store(cmd, supervisorStart{read: statusRead, write: statusWrite, target: cmd.Path})
	cmd.Args = append([]string{self, supervisorCommand, layout, string(priority), cmd.Path}, cmd.Args...)
	cmd.Path = self
	// Under the protected launch nothing the engine starts executes inside
	// the protected namespace, whose processes may execute only the
	// generation and the administrator's executables: every supervisor,
	// a confinement helper's included, starts through the broker.
	if err := relayThroughBroker(cmd); err != nil {
		_ = read.Close()
		_ = write.Close()
		_ = statusRead.Close()
		_ = statusWrite.Close()
		supervisorStarts.Delete(cmd)
		cleanup()
		return nil, nil, err
	}
	return cmd, func() {
		_ = read.Close()
		_ = write.Close()
		_ = statusRead.Close()
		_ = statusWrite.Close()
		supervisorStarts.Delete(cmd)
		cleanup()
	}, nil
}

// commandSupervisor reports a supervised command: its supervisor, or the
// broker relay standing in for a supervisor started outside the protected
// namespace, which forwards the same signals.
func commandSupervisor(cmd *exec.Cmd) bool {
	if cmd == nil || len(cmd.Args) < 2 {
		return false
	}
	return cmd.Args[1] == supervisorCommand || cmd.Args[1] == relayCommand && len(cmd.Args) > 2 && cmd.Args[2] == supervisorCommand
}

func signalSupervisor(pid int, start int64, hard bool) bool {
	sig := syscall.SIGTERM
	if hard {
		sig = syscall.SIGUSR2
	}
	return osprocess.Signal(osprocess.Incarnation{PID: pid, Start: start}, sig) == nil
}

// supervisorTarget is the command the parent asked the supervisor to start.
type supervisorTarget struct {
	descriptors string
	priority    ProcessPriority
	path        string
	args        []string
}

func parseSupervisorTarget(args []string) (supervisorTarget, bool) {
	if len(args) < 4 {
		return supervisorTarget{}, false
	}
	if !validFileLayout(args[0]) {
		return supervisorTarget{}, false
	}
	return supervisorTarget{descriptors: args[0], priority: ProcessPriority(args[1]), path: args[2], args: args[3:]}, true
}

// command hands the target the descriptors its parent installed for it: the
// standard streams at 0-2, then its extra files from 3.
func (t supervisorTarget) command() *exec.Cmd {
	cmd := &exec.Cmd{Path: t.path, Args: t.args, Env: os.Environ()}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.ExtraFiles = make([]*os.File, len(t.descriptors))
	for i := range t.descriptors {
		if t.descriptors[i] == '1' {
			cmd.ExtraFiles[i] = os.NewFile(uintptr(3+i), "target-descriptor")
		}
	}
	cmd.SysProcAttr = foregroundTerminal(0, 0)
	return cmd
}

// foregroundTerminal places a target on fd in the terminal's foreground group
// when fd is the controlling terminal of pid's session.
func foregroundTerminal(fd, pid int) *syscall.SysProcAttr {
	sid, err := unix.IoctlGetInt(fd, unix.TIOCGSID)
	if err != nil {
		return nil
	}
	if own, err := unix.Getsid(pid); err != nil || sid != own {
		return nil
	}
	// The terminal signals its foreground group. The target's own group
	// holds the foreground, so Ctrl-C reaches the program on the terminal
	// and not the supervisor, which would end the whole command.
	return &syscall.SysProcAttr{Foreground: true, Ctty: fd}
}

// launchFailure reports the errno the parent's fork/exec would have seen.
func launchFailure(err error) supervisorLaunchResult {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return supervisorLaunchResult{Errno: int(errno)}
	}
	return supervisorLaunchResult{Errno: int(syscall.EIO)}
}

// reportLaunch answers supervisorStartupError with the target's launch errno
// and the supervisor's own PID in its execution namespace.
func reportLaunch(status io.WriteCloser, started error) error {
	launch := supervisorLaunchResult{PID: os.Getpid()}
	if started != nil {
		launch = launchFailure(started)
	}
	err := json.NewEncoder(status).Encode(launch)
	return errors.Join(err, status.Close())
}

// awaitEngineLoss closes the returned channel once the engine's end of the
// lifetime pipe closes, which also happens when the engine dies.
func awaitEngineLoss(monitor *os.File) <-chan struct{} {
	gone := make(chan struct{})
	go func() {
		var b [1]byte
		_, _ = monitor.Read(b[:])
		_ = monitor.Close()
		close(gone)
	}()
	return gone
}

func notifySupervisorSignals(events chan<- os.Signal, terminal bool) func() {
	signal.Notify(events, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR2)
	if !terminal {
		signal.Notify(events, syscall.SIGINT)
		return func() { signal.Stop(events) }
	}
	// On a terminal, Ctrl-C signals the foreground group directly; catching
	// SIGINT separately keeps the supervisor alive without settling the
	// session, while execve resets the child's disposition to default.
	ignored := make(chan os.Signal, 1)
	signal.Notify(ignored, syscall.SIGINT)
	return func() {
		signal.Stop(ignored)
		signal.Stop(events)
	}
}

// runCommandSupervisor retains orphaned descendants inside one command's lineage.
func runCommandSupervisor(args []string) int {
	target, ok := parseSupervisorTarget(args)
	if !ok {
		return 125
	}
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return 125
	}
	fd, err := unix.PidfdOpen(os.Getpid(), 0)
	if err != nil {
		return 125
	}
	_ = unix.Close(fd)
	beforeSupervisorSignals()
	_, termErr := unix.IoctlGetTermios(0, unix.TCGETS)
	events := make(chan os.Signal, 4)
	defer notifySupervisorSignals(events, termErr == nil)()
	lifetime, status := 3+len(target.descriptors), 4+len(target.descriptors)
	// Exec cleared close-on-exec on the supervisor's own pipes; keep them from the target.
	syscall.CloseOnExec(lifetime)
	syscall.CloseOnExec(status)
	gone := awaitEngineLoss(os.NewFile(uintptr(lifetime), "engine-lifetime"))
	cmd := target.command()
	started := startSupervisorTarget(cmd, target.priority)
	reported := reportLaunch(os.NewFile(uintptr(status), "command-startup"), started)
	if started != nil {
		return 127
	}
	if reported != nil {
		// The parent fails a launch it cannot confirm; stop the primary so the tree settles.
		_ = cmd.Process.Kill()
	}
	for _, file := range cmd.ExtraFiles {
		if file != nil {
			_ = file.Close()
		}
	}
	finished := make(chan error, 1)
	go func() { finished <- cmd.Wait() }()
	code, sig := supervisorExit(supervision{
		root: os.Getpid(), finished: finished, events: events, gone: gone,
		grace: TerminateGrace, reap: reapAdoptedChildren,
	}.settle())
	if sig != 0 {
		exitWithSignal(sig)
	}
	return code
}

// supervisorExit maps the primary's wait result to the supervisor's exit code,
// and to the signal to re-raise when one killed the primary.
func supervisorExit(result error) (int, syscall.Signal) {
	if result == nil {
		return 0, 0
	}
	var exit *exec.ExitError
	if !errors.As(result, &exit) {
		return 125, 0
	}
	if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal()), status.Signal()
	}
	return exit.ExitCode(), 0
}

// exitWithSignal preserves the primary child's wait status after tree settlement.
func exitWithSignal(sig syscall.Signal) {
	runtime.LockOSThread()
	action := struct {
		handler, flags, restorer uintptr
		mask                     uint64
	}{}
	// Go exposes no SIG_DFL reset, and its own handler would exit 2 or print a
	// traceback for signals such as SIGQUIT instead of dying by the signal.
	_, _, _ = unix.RawSyscall6(unix.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&action)), 0, 8, 0, 0) //nolint:gosec // G103 — zeroed kernel sigaction (SIG_DFL), 8-byte sigset
	mask := uint64(1) << (uint(sig) - 1)
	_, _, _ = unix.RawSyscall6(unix.SYS_RT_SIGPROCMASK, unix.SIG_UNBLOCK, uintptr(unsafe.Pointer(&mask)), 0, 8, 0, 0) //nolint:gosec // G103 — 8-byte kernel sigset for one signal
	_ = syscall.Kill(os.Getpid(), sig)
}

// Forking from the configured thread gives the primary its requested priority.
func startSupervisorTarget(cmd *exec.Cmd, priority ProcessPriority) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if priority == ProcessPriorityBelowNormal {
		tid := unix.Gettid()
		nice, err := processNice(tid)
		if err != nil {
			return err
		}
		if nice < DefaultBelowNormalNice {
			if err := syscall.Setpriority(syscall.PRIO_PROCESS, tid, DefaultBelowNormalNice); err != nil {
				return err
			}
		}
	}
	return cmd.Start()
}

// launchTarget names the program a started command runs; a supervised
// command records its target before the supervisor replaces cmd.Path, and a
// relayed command carries its target after the relay layout.
func launchTarget(cmd *exec.Cmd) string {
	if value, ok := supervisorStarts.Load(cmd); ok {
		return value.(supervisorStart).target
	}
	if relayedCommand(cmd) && len(cmd.Args) > 3 {
		return cmd.Args[3]
	}
	return cmd.Path
}
