//go:build linux

package linuxsandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// signalReportFD is where the inner helper finds its report pipe to the
// outer helper. The plan is on 3, the marker on 4, and the control socket on 6.
const signalReportFD = 5

// InheritedStartFD follows the four fixed namespace-relay descriptors.
const InheritedStartFD = 7

// reportReady is the report byte that says the inner helper has its signal
// handlers; reportSettled prefixes the processes still alive in the PID namespace
// at settlement, as a 4-byte count, a 2-byte length and that many bytes of their
// names, little-endian and joined by newlines; reportSettledUnavailable
// marks an unreadable /proc measurement without altering the target's exit
// status; any other byte in 1..64 names the signal that killed the target.
const (
	reportReady              = 0xff
	reportSettled            = 0xfe
	reportSettledUnavailable = 0xfd
)

// Channels connect a relaunched helper to the launch it belongs to.
type Channels struct {
	// Marker is the lineage marker, when there is one. The outer helper keeps
	// it, so the broker attributes the connections it forwards to the action.
	Marker *os.File
	// Refusals receives each refused socket call when it is set.
	Refusals *os.File
	// Inherited follow the helper's fixed descriptors, from InheritedStartFD.
	Inherited []*os.File
	// Helpers receives the sandbox's own processes, which stay beside the
	// target and cannot be inspected, before the target can start.
	Helpers func(pids []int)
}

// Relaunch runs the helper again as PID 1 of fresh user, mount, PID, and
// network namespaces, hands it the plan over an inherited pipe, serves what it
// hands back over the control socket, and relays signals and exit status until
// it ends. The returned signal, when set, killed the target and should end this process
// the same way. ended are the live processes still in the launch's PID namespace
// when the target exited, with a negative count when they could not be counted.
func Relaunch(self string, args []string, plan []byte, network Network, channels Channels) (code int, sig syscall.Signal, ended osprocess.Ended, err error) {
	var parsed Plan
	if err := json.Unmarshal(plan, &parsed); err != nil {
		return 0, 0, osprocess.Ended{}, fmt.Errorf("decode plan: %w", err)
	}
	// Keep marker alive for the full lifetime of Relaunch so any caller-owned
	// *os.File finalizer cannot close the outer helper's lineage marker while
	// the forwarder is dialing the egress broker.
	defer runtime.KeepAlive(channels.Marker)
	// The parent-death signal is tied to the thread that forks.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Snapshot standard streams before another launch resource can reuse a closed slot.
	cmd := exec.CommandContext(context.Background(), self, args...)
	settleStreams, err := handoverStandardStreams(cmd)
	if err != nil {
		return 0, 0, osprocess.Ended{}, err
	}
	defer func() { err = errors.Join(err, settleStreams()) }()
	read, write, err := os.Pipe()
	if err != nil {
		return 0, 0, osprocess.Ended{}, fmt.Errorf("plan pipe: %w", err)
	}
	report, reportWrite, err := os.Pipe()
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		return 0, 0, osprocess.Ended{}, fmt.Errorf("signal report pipe: %w", err)
	}
	defer func() { _ = report.Close() }()
	control, controlChild, err := controlPair()
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		_ = reportWrite.Close()
		return 0, 0, osprocess.Ended{}, fmt.Errorf("control socket: %w", err)
	}
	// A nil *os.File stored in the interface would not read as no feed.
	var lines io.Writer
	if channels.Refusals != nil {
		lines = channels.Refusals
	}
	sup, err := newSupervisor(control, parsed.Filesystem, network, lines)
	if err != nil {
		_ = read.Close()
		_ = write.Close()
		_ = reportWrite.Close()
		_ = control.Close()
		_ = controlChild.Close()
		return 0, 0, osprocess.Ended{}, err
	}
	defer sup.close()
	// A nil marker leaves its descriptor closed in the child.
	cmd.ExtraFiles = append([]*os.File{read, channels.Marker, reportWrite, controlChild}, channels.Inherited...)
	cmd.SysProcAttr = namespaceAttr()
	events := notifyForwarded()
	defer signal.Stop(events)
	err = cmd.Start()
	for _, file := range channels.Inherited {
		_ = file.Close()
	}
	_ = read.Close()
	_ = reportWrite.Close()
	_ = controlChild.Close()
	if err != nil {
		_ = write.Close()
		return 0, 0, osprocess.Ended{}, classifyLaunch(err, sysctlIs(appArmorUsernsSysctl, 1))
	}
	sup.helpers, sup.announce = []int{cmd.Process.Pid}, channels.Helpers
	go sup.serve()
	go func() {
		defer func() { _ = write.Close() }()
		_, _ = io.Copy(write, bytes.NewReader(plan))
	}()
	ready := make(chan struct{})
	type reportResult struct {
		sig         syscall.Signal
		ended       osprocess.Ended
		unavailable bool
	}
	reported := make(chan reportResult, 1)
	go func() {
		rSig, rEnded, rUnavailable := readReport(report, ready)
		reported <- reportResult{sig: rSig, ended: rEnded, unavailable: rUnavailable}
	}()
	code, sig, held := relay(cmd.Process.Pid, cmd.Wait, events, ready)
	rep := <-reported
	if rep.unavailable {
		ended.Count = -1
	} else {
		ended = rep.ended
	}
	switch {
	case rep.sig != 0:
		sig = rep.sig
	case len(held) > 0:
		// The inner helper ended before it could take the signal it was sent.
		sig = held[0]
	}
	return code, sig, ended, nil
}

// readReport reads the inner helper's report pipe until it closes, closing
// ready when the helper says its handlers are in place, and returns the
// signal it named, the leftover processes it reported, and whether
// the settlement count measurement failed.
func readReport(report io.Reader, ready chan<- struct{}) (sig syscall.Signal, settled osprocess.Ended, unavailable bool) {
	readyClosed := false
	frames := bufio.NewReader(report)
	for {
		b, err := frames.ReadByte()
		if err != nil {
			return sig, settled, unavailable
		}
		switch {
		case b == reportReady && !readyClosed:
			close(ready)
			readyClosed = true
		case b == reportSettled:
			settled = readSettled(frames)
		case b == reportSettledUnavailable:
			unavailable = true
		case b != 0 && b < 65:
			sig = syscall.Signal(b)
		}
	}
}

func readSettled(frames io.Reader) osprocess.Ended {
	var head [6]byte
	if _, err := io.ReadFull(frames, head[:]); err != nil {
		return osprocess.Ended{}
	}
	names := make([]byte, binary.LittleEndian.Uint16(head[4:]))
	if _, err := io.ReadFull(frames, names); err != nil {
		names = nil
	}
	return osprocess.Ended{Count: int(binary.LittleEndian.Uint32(head[:])), Names: SplitNames(names)}
}

// maxNames keeps a report with names within one atomic pipe write.
const maxNames = 1024

// JoinNames puts as many whole names into one report as it has room for.
func JoinNames(names []string) []byte {
	var joined []byte
	for _, name := range names {
		if len(joined)+len(name)+1 > maxNames {
			break
		}
		if len(joined) > 0 {
			joined = append(joined, '\n')
		}
		joined = append(joined, name...)
	}
	return joined
}

// SplitNames reads what JoinNames wrote.
func SplitNames(joined []byte) []string {
	if len(joined) == 0 {
		return nil
	}
	return strings.Split(string(joined), "\n")
}

// heldSignals receives the forwarded signals in the inner helper from before
// the target exists, so none is lost or handled by the runtime meanwhile.
var heldSignals chan os.Signal

// reportFile is the inner helper's report pipe, opened once: a second *os.File
// for the descriptor would close it when the first is collected.
var reportFile *os.File

// HoldSignals takes the forwarded signals in the inner helper and tells the
// outer helper it may now forward them. Until then the outer helper keeps
// them: Go's own handler would end PID 1 with exit 2, not by the signal.
func HoldSignals() {
	heldSignals = notifyForwarded()
	reportFile = reportPipe()
	if reportFile != nil {
		_, _ = reportFile.Write([]byte{reportReady})
	}
}

// ReportSignal names the signal that killed the target to the outer helper.
// The inner helper is PID 1 of its PID namespace, which the kernel never lets
// die by a signal it sends itself, so the outer helper dies by it instead.
func ReportSignal(sig syscall.Signal) {
	if reportFile != nil {
		_, _ = reportFile.Write([]byte{byte(sig)})
	}
}

// ReportSettled reports the live command processes that remained in the PID
// namespace when the target exited, right before PID 1 ends them.
func ReportSettled(ended osprocess.Ended) {
	if reportFile == nil || ended.Count <= 0 {
		return
	}
	names := JoinNames(ended.Names)
	frame := make([]byte, 7, 7+len(names))
	frame[0] = reportSettled
	binary.LittleEndian.PutUint32(frame[1:], uint32(ended.Count)) // #nosec G115 -- count > 0
	binary.LittleEndian.PutUint16(frame[5:], uint16(len(names)))  // #nosec G115 -- at most maxNames
	_, _ = reportFile.Write(append(frame, names...))
}

// ReportSettledUnavailable tells the outer helper that counting leftover
// namespace processes failed, without altering the target's exit status.
func ReportSettledUnavailable() {
	if reportFile != nil {
		_, _ = reportFile.Write([]byte{reportSettledUnavailable})
	}
}

// reportPipe is the inherited report pipe, or nil when this helper was not
// started by Relaunch and the descriptor is something else or nothing.
func reportPipe() *os.File {
	var st unix.Stat_t
	if unix.Fstat(signalReportFD, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFIFO {
		return nil
	}
	return os.NewFile(signalReportFD, "signal-report")
}

// namespaceAttr creates the namespaces, maps this one uid and gid onto
// themselves, keeps the capabilities the inner helper needs to build the
// boundary, and ends the inner helper if this process dies.
func namespaceAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Cloneflags:                 unix.CLONE_NEWUSER | unix.CLONE_NEWNS | unix.CLONE_NEWPID | unix.CLONE_NEWNET | unix.CLONE_NEWIPC,
		UidMappings:                []syscall.SysProcIDMap{{ContainerID: os.Getuid(), HostID: os.Getuid(), Size: 1}},
		GidMappings:                []syscall.SysProcIDMap{{ContainerID: os.Getgid(), HostID: os.Getgid(), Size: 1}},
		GidMappingsEnableSetgroups: false,
		AmbientCaps:                []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_NET_ADMIN, unix.CAP_NET_BIND_SERVICE, unix.CAP_SETPCAP},
		Pdeathsig:                  syscall.SIGKILL,
	}
}

// Supervise runs the target as this process's child and stays as the
// sandbox's reaper: it forwards the host's signals, collects every process the
// target leaves, and ends with the target's status. afterStart runs once the
// target exists. ended are the live command processes still in the launch's PID
// namespace after the target exited, with a negative count when they could not be
// counted. The returned error is the raw exec failure,
// for the caller to classify.
func Supervise(path string, argv, env []string, files []uintptr, afterStart func()) (code int, sig syscall.Signal, ended osprocess.Ended, err error) {
	// The target must not inherit the outer helper's report pipe or control socket.
	syscall.CloseOnExec(signalReportFD)
	syscall.CloseOnExec(controlFD)
	if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
		return 0, 0, osprocess.Ended{}, fmt.Errorf("child subreaper: %w", err)
	}
	if err := askToStart(path); err != nil {
		return 0, 0, osprocess.Ended{}, err
	}
	// A process that could read this one's memory or take its descriptors
	// could speak for it on the control socket. The target's own dumpable
	// flag is reset when it executes.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return 0, 0, osprocess.Ended{}, fmt.Errorf("dumpable: %w", err)
	}
	if files == nil {
		files = []uintptr{0, 1, 2}
	}
	pid, err := syscall.ForkExec(path, argv, &syscall.ProcAttr{Env: env, Files: files})
	if err != nil {
		return 0, 0, osprocess.Ended{}, err
	}
	go serveSocketRequests()
	if afterStart != nil {
		afterStart()
	}
	events := heldSignals
	if events == nil {
		events = notifyForwarded()
	}
	// The forwarded signals stay held until this PID 1 exits: one arriving
	// after the target ends would otherwise reach Go's handler, which exits 2.
	code, sig, _ = relay(pid, func() error { return reapUntil(pid) }, events, nil)
	reapExitedZombies()
	ended, countErr := liveNamespaceProcesses("/proc", performerPID)
	if countErr != nil {
		ended.Count = -1
	}
	return code, sig, ended, nil
}

// askToStart opens the target's file while the supervisor can still read this
// process's memory, so that a path rule can keep the file from starting. A file
// that the user may run and not read has no content to keep.
func askToStart(path string) error {
	if unix.Access(path, unix.R_OK) != nil {
		return nil //nolint:nilerr // An unreadable file needs no question.
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	return unix.Close(fd)
}

// reapExitedZombies collects any already-exited adopted children so the
// settlement scan counts only processes that are still live.
func reapExitedZombies() {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
		if pid <= 0 || err != nil {
			return
		}
	}
}

// liveNamespaceProcesses finds the non-zombie processes in procRoot other
// than PID 1 and excludePID (the host-started performer, when present).
// Processes that vanish mid-scan (ENOENT/ESRCH) are skipped; an unreadable
// procRoot or non-benign stat error is returned so callers distinguish an
// unavailable measurement from an observed zero.
func liveNamespaceProcesses(procRoot string, excludePID int) (osprocess.Ended, error) {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return osprocess.Ended{}, fmt.Errorf("read %s: %w", procRoot, err)
	}
	var live osprocess.Ended
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 1 || pid == excludePID {
			continue
		}
		raw, err := os.ReadFile(procRoot + "/" + entry.Name() + "/stat") // #nosec G304 -- numeric /proc entry in own PID namespace
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			return osprocess.Ended{}, fmt.Errorf("read %s/%d/stat: %w", procRoot, pid, err)
		}
		if name, runs := processStatLive(raw); runs {
			live.Add(name)
		}
	}
	return live, nil
}

// processStatLive reads the program's name and whether the process still runs.
func processStatLive(raw []byte) (string, bool) {
	openIdx, closeIdx := bytes.IndexByte(raw, '('), bytes.LastIndexByte(raw, ')')
	if openIdx < 0 || closeIdx < openIdx || closeIdx+2 >= len(raw) {
		return "", false
	}
	rest := bytes.TrimLeft(raw[closeIdx+1:], " \t")
	if len(rest) == 0 {
		return "", false
	}
	state := rest[0]
	return string(raw[openIdx+1 : closeIdx]), state != 'Z' && state != 'X' && state != 'x'
}

// reapUntil collects every exited child until the target itself is collected,
// and returns its status as os/exec would report it.
func reapUntil(target int) error {
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-1, &status, 0, nil)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return fmt.Errorf("wait for target: %w", err)
		}
		if pid == target {
			if status.Exited() && status.ExitStatus() == 0 {
				return nil
			}
			return &exitStatusError{status: status}
		}
	}
}

// exitStatusError carries a wait status the way exec.ExitError does.
type exitStatusError struct{ status syscall.WaitStatus }

func (e *exitStatusError) Error() string { return "target exited" }
func (e *exitStatusError) Sys() any      { return e.status }

func notifyForwarded() chan os.Signal {
	events := make(chan os.Signal, 8)
	signal.Notify(events, forwardedSignals()...)
	if stdinIsTerminal() {
		absorbTerminalSignals()
	}
	return events
}

// absorbTerminalSignals keeps the terminal's job-control signals from ending or
// stopping a helper. The terminal delivers them to the target in the same
// foreground group itself, and an interpreter that handles Ctrl-C must outlive
// it. Handling rather than ignoring them leaves the target's dispositions at
// their defaults across exec.
func absorbTerminalSignals() {
	absorbed := make(chan os.Signal, 8)
	signal.Notify(absorbed, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTSTP)
	go func() {
		for range absorbed {
		}
	}()
}

// relay forwards events to the child until wait returns, then maps the
// child's status to an exit code and the signal that killed it. With a ready
// channel, signals are held until it closes; held returns those never sent.
func relay(child int, wait func() error, events <-chan os.Signal, ready <-chan struct{}) (code int, sig syscall.Signal, held []syscall.Signal) {
	finished := make(chan error, 1)
	go func() { finished <- wait() }()
	if ready == nil {
		open := make(chan struct{})
		close(open)
		ready = open
	}
	isReady := false
	for {
		select {
		case <-ready:
			ready, isReady = nil, true
			for _, s := range held {
				_ = syscall.Kill(child, s)
			}
			held = nil
		case ev := <-events:
			s, ok := ev.(syscall.Signal)
			switch {
			case !ok:
			case isReady:
				_ = syscall.Kill(child, s)
			default:
				held = append(held, s)
			}
		case err := <-finished:
			code, sig = exitOf(err)
			return code, sig, held
		}
	}
}

// forwardedSignals are the signals the host may send the helper for the
// target. A terminal delivers its own signals to the whole foreground group,
// so those are not forwarded again when the helper is attached to one.
func forwardedSignals() []os.Signal {
	signals := []os.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGCONT, syscall.SIGALRM}
	if !stdinIsTerminal() {
		signals = append(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTSTP)
	}
	return signals
}

func stdinIsTerminal() bool {
	_, err := unix.IoctlGetTermios(0, unix.TCGETS)
	return err == nil
}

// exitOf maps a wait result to the exit code and killing signal to mirror.
func exitOf(err error) (int, syscall.Signal) {
	if err == nil {
		return 0, 0
	}
	var sys interface{ Sys() any }
	if !errors.As(err, &sys) {
		return 125, 0
	}
	status, ok := sys.Sys().(syscall.WaitStatus)
	if !ok {
		return 125, 0
	}
	if status.Signaled() {
		return 128 + int(status.Signal()), status.Signal()
	}
	return status.ExitStatus(), 0
}

// ExitWithSignal ends this process by the signal that ended the child, so the
// host sees the same wait status. It falls back to 128 plus the signal number.
func ExitWithSignal(sig syscall.Signal) {
	FlushCoverage()
	runtime.LockOSThread()
	action := struct {
		handler, flags, restorer uintptr
		mask                     uint64
	}{}
	// Go exposes no SIG_DFL reset, and its own handler would exit 2 or print a
	// traceback for signals such as SIGQUIT instead of dying by the signal.
	_, _, _ = unix.RawSyscall6(unix.SYS_RT_SIGACTION, uintptr(sig), uintptr(unsafe.Pointer(&action)), 0, 8, 0, 0)
	mask := uint64(1) << (uint(sig) - 1)
	_, _, _ = unix.RawSyscall6(unix.SYS_RT_SIGPROCMASK, unix.SIG_UNBLOCK, uintptr(unsafe.Pointer(&mask)), 0, 8, 0, 0)
	// Aimed at this thread, the signal lands before the syscall returns; a
	// process-wide kill would race the exit below.
	_ = unix.Tgkill(os.Getpid(), unix.Gettid(), sig)
	os.Exit(128 + int(sig))
}
