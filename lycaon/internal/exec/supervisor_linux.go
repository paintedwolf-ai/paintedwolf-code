//go:build linux

package exec

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/helperprocess"
	"github.com/lycaon/lycaon/internal/osprocess"
)

const supervisorCommand = helperprocess.CommandSupervisor

var supervisorStarts sync.Map // *exec.Cmd -> supervisorStart

// beforeSupervisorSignals runs while a signal would still kill the supervisor
// before it reports launch; tests hold that window open.
var beforeSupervisorSignals = func() {}

// supervisorLaunchResult is a supervisor's first report, made when it launched
// its target or failed to.
type supervisorLaunchResult struct {
	Errno int `json:"errno"`
	PID   int `json:"pid,omitempty"`
}

// supervisorLastReport is one report made after launch. The supervisor and its
// relay write to one pipe, so each report names its kind.
type supervisorLastReport struct {
	End      *supervisorEndResult `json:"end,omitempty"`
	Delivery *brokerExitReceipt   `json:"delivery,omitempty"`
}

// supervisorEndResult is a supervisor's last report. Left says what it could not
// end of its command, Programs who that is.
type supervisorEndResult struct {
	Left     string                  `json:"left,omitempty"`
	Programs []osprocess.Incarnation `json:"programs,omitempty"`
	// Ended are the programs that an unsandboxed command had left running when its
	// stop began.
	Ended osprocess.Ended `json:"ended,omitzero"`
}

// supervisorStart is the parent's view of one supervisor's reports.
type supervisorStart struct {
	read, write *os.File
	// lifetime is the engine's end of the pipe that tells a supervisor when the
	// engine is gone. A byte on it says that its report has arrived.
	lifetime *os.File
	// watched is the supervisor's end of it.
	watched *os.File
	target  string
}

// supervisorLaunch reads a supervised start's report: the supervisor's PID in
// its execution namespace, or the target's launch failure. Once a target may
// run, end reads what the supervisor left of it, and blocks until the supervisor
// has said so or is gone. The pipes are closed once the last report is in, whether
// or not anybody asks for it. An unsupervised command reports nothing.
func supervisorLaunch(cmd *exec.Cmd) (served int, end func(*os.ProcessState) (osprocess.Ended, error), err error) {
	value, ok := supervisorStarts.LoadAndDelete(cmd)
	if !ok {
		return 0, nil, nil
	}
	start := value.(supervisorStart)
	_, _ = start.write.Close(), start.watched.Close()
	reports := json.NewDecoder(start.read)
	var result supervisorLaunchResult
	if err = reports.Decode(&result); err != nil {
		err = fmt.Errorf("command supervisor startup: %w", err)
	} else if result.Errno != 0 {
		start.close()
		return 0, nil, &os.PathError{Op: "fork/exec", Path: start.target, Err: syscall.Errno(result.Errno)}
	}
	left := make(chan supervisorEndOutcome, 1)
	go func() { left <- start.takeEnd(cmd, reports) }()
	return max(result.PID, 0), func(state *os.ProcessState) (osprocess.Ended, error) {
		outcome := <-left
		return outcome.ended, outcome.err(state)
	}, err
}

type supervisorEndOutcome struct {
	left    error
	ended   osprocess.Ended
	relayed bool
	receipt brokerExitReceipt
}

func (o supervisorEndOutcome) err(state *os.ProcessState) error {
	if o.relayed && !o.receipt.matches(state) {
		if o.left == nil {
			return ErrBrokerExitUnknown
		}
		return errors.Join(o.left, ErrBrokerExitUnknown)
	}
	return o.left
}

// takeEnd awaits the supervisor's last report. The companion learns the programs
// that it names before the supervisor may go, so that somebody always knows them.
func (s supervisorStart) takeEnd(cmd *exec.Cmd, reports *json.Decoder) supervisorEndOutcome {
	defer s.close()
	last, left := supervisorLeft(reports)
	if left != nil {
		if cmd.Process != nil {
			trackReaperMembers(cmd.Process.Pid, leftPrograms(left))
		}
		_, _ = s.lifetime.Write([]byte{1}) // one that is gone needs no answer
	}
	outcome := supervisorEndOutcome{left: left, relayed: relayedCommand(cmd)}
	if last.End != nil {
		outcome.ended = last.End.Ended
	}
	if outcome.relayed {
		if last.Delivery == nil {
			last = supervisorLastReport{}
			_ = reports.Decode(&last)
		}
		if last.Delivery != nil {
			outcome.receipt = *last.Delivery
		}
	}
	return outcome
}

func (s supervisorStart) close() {
	for _, file := range []*os.File{s.read, s.write, s.watched, s.lifetime} {
		_ = file.Close()
	}
}

// supervisorLeft reads the next report and what it says that the supervisor left.
// A report by the relay in its place says that the supervisor made none.
func supervisorLeft(reports *json.Decoder) (supervisorLastReport, error) {
	var last supervisorLastReport
	if err := reports.Decode(&last); err != nil {
		return supervisorLastReport{}, fmt.Errorf("the command supervisor ended without a report: %w", err)
	}
	switch {
	case last.End == nil:
		return last, errors.New("the command supervisor ended without a report")
	case last.End.Left != "":
		return last, &unended{cause: errors.New(last.End.Left), programs: last.End.Programs}
	default:
		return last, nil
	}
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
	start := supervisorStart{read: statusRead, write: statusWrite, lifetime: write, watched: read, target: cmd.Path}
	supervisorStarts.Store(cmd, start)
	if confine.ReportsSettlement(cmd) {
		layout = "settlement:" + layout
	}
	if leavesPrograms(cmd) {
		layout = "leaves:" + layout
	}
	cmd.Args = append([]string{self, supervisorCommand, layout, string(priority), cmd.Path}, cmd.Args...)
	cmd.Path = self
	cmd.Env = helperprocess.Environment(cmd.Env)
	// Under the protected launch nothing the engine starts executes inside
	// the protected namespace, whose processes may execute only the
	// generation and the administrator's executables: every supervisor,
	// a confinement helper's included, starts through the broker.
	if err := relayThroughBroker(cmd); err != nil {
		start.close()
		supervisorStarts.Delete(cmd)
		cleanup()
		return nil, nil, err
	}
	return cmd, func() {
		if _, unread := supervisorStarts.LoadAndDelete(cmd); unread {
			start.close()
		}
		_ = start.lifetime.Close() // a supervisor that still runs learns that nobody hears it
		cleanup()
	}, nil
}

// commandSupervisor reports a supervised command: its supervisor, or the
// broker relay standing in for a supervisor started outside the protected
// namespace, which forwards the same signals.
func commandSupervisor(cmd *exec.Cmd) bool { return cmd != nil && supervisorArguments(cmd.Args) }

func supervisorArguments(args []string) bool {
	return len(args) > 1 && args[1] == supervisorCommand ||
		len(args) > 2 && args[1] == relayCommand && args[2] == supervisorCommand
}

// runsSupervisor reports that inc is a command supervisor by the arguments it was
// started with, which no program below it can change.
func runsSupervisor(inc osprocess.Incarnation) (bool, error) {
	arguments, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", inc.PID))
	if !inc.Phase().MayRun() {
		return false, nil
	}
	return err == nil && supervisorArguments(strings.Split(string(arguments), "\x00")), err
}

func signalSupervisor(pid int, start int64, hard bool) bool {
	sig := syscall.SIGTERM
	if hard {
		sig = syscall.SIGUSR2
	}
	return procsignal.Signal(osprocess.Incarnation{PID: pid, Start: start}, sig) == nil
}

// supervisorTarget is the command the parent asked the supervisor to start.
type supervisorTarget struct {
	descriptors string
	settlement  bool
	// leaves is LaunchPlan.leavesPrograms.
	leaves   bool
	priority ProcessPriority
	path     string
	args     []string
}

func parseSupervisorTarget(args []string) (supervisorTarget, bool) {
	if len(args) < 4 {
		return supervisorTarget{}, false
	}
	layout, leaves := strings.CutPrefix(args[0], "leaves:")
	layout, settlement := strings.CutPrefix(layout, "settlement:")
	if !validFileLayout(layout) {
		return supervisorTarget{}, false
	}
	return supervisorTarget{descriptors: layout, settlement: settlement, leaves: leaves, priority: ProcessPriority(args[1]), path: args[2], args: args[3:]}, true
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

// reportLaunch answers supervisorLaunch with the target's launch errno
// and the supervisor's own PID in its execution namespace.
func reportLaunch(reports *json.Encoder, started error) error {
	launch := supervisorLaunchResult{PID: os.Getpid()}
	if started != nil {
		launch = launchFailure(started)
	}
	return reports.Encode(launch)
}

// reportEnd tells the engine what is left of the command.
func reportEnd(reports *json.Encoder, ended osprocess.Ended, left error) {
	result := supervisorEndResult{Ended: ended}
	if left != nil {
		result.Left, result.Programs = left.Error(), leftPrograms(left)
	}
	_ = reports.Encode(supervisorLastReport{End: &result}) //nolint:errchkjson // An engine still there takes a missing report as an incomplete stop.
}

// watchEngine closes taken once the engine says that it has the last report, and
// gone once its end of the lifetime pipe closes, as it does when the engine dies.
func watchEngine(monitor *os.File) (taken, gone <-chan struct{}) {
	received, lost := make(chan struct{}), make(chan struct{})
	go func() {
		defer func() { _ = monitor.Close() }()
		var b [1]byte
		if n, _ := monitor.Read(b[:]); n > 0 {
			close(received)
			return
		}
		close(lost)
	}()
	return received, lost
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
	taken, gone := watchEngine(os.NewFile(uintptr(lifetime), "engine-lifetime"))
	cmd := target.command()
	reports := json.NewEncoder(os.NewFile(uintptr(status), "supervisor-reports"))
	var settlement func(int, syscall.Signal) (int, syscall.Signal)
	if target.settlement {
		settlement, err = confine.RelaySettlement(cmd)
		if err != nil {
			_ = reportLaunch(reports, err)
			return 125
		}
	}
	started := startSupervisorTarget(cmd, target.priority)
	reported := reportLaunch(reports, started)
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
	result, ended, left := supervision{
		root: os.Getpid(), primary: cmd.Process.Pid, leaves: target.leaves, finished: finished, events: events, gone: gone,
		grace: TerminateGrace, ops: treeOps(),
	}.settle()
	reportEnd(reports, ended, left)
	if left != nil {
		select {
		case <-taken:
		case <-gone:
			reapChildren(0) // nobody else knows them, as in settle
		}
	}
	code, sig := supervisorExit(result)
	if settlement != nil {
		code, sig = settlement(code, sig)
	}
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
		if err := osprocess.RaiseNice(unix.Gettid(), DefaultBelowNormalNice); err != nil {
			return err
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
