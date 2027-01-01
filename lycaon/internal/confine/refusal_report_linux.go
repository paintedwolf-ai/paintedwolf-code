//go:build linux

package confine

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
	"github.com/lycaon/lycaon/internal/osprocess"
)

// helperRefusalFDArg is the refusal pipe this helper was given, or -1.
var helperRefusalFDArg = -1
var helperSettleFDArg = -1

func resetHelperReportFDs() {
	helperRefusalFDArg = -1
	helperSettleFDArg = -1
}

func setHelperRefusalFD(fd int) { helperRefusalFDArg = fd }

func setHelperSettleFD(fd int) { helperSettleFDArg = fd }

// feedFor is the feed of a bound action's tag; nil for an unbound one.
func (w *refusalWatchT) feedFor(tag string) *refusalFeed {
	if tag == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.feeds[tag]
}

// supervisedRefusalReports is true on Linux: no system stream exists, and
// each launch's supervising helper reports the socket calls it refused on a
// pipe of its own.
func supervisedRefusalReports() bool { return true }

func newRefusalSource(string, ProcessCustody) refusalSource { return nil }

// refusalReport opens the pipe a launch's supervising helper reports on and
// reads it into the action's feed until the helper exits. The returned
// function closes the host's copy of the write end once the helper starts.
func refusalReport(c Confinement) (*os.File, func()) {
	feed := refusalWatch.feedFor(c.refusalTag)
	if feed == nil {
		return nil, func() {}
	}
	read, write, err := os.Pipe()
	if err != nil {
		feed.degrade(WitnessIncomplete)
		return nil, func() {}
	}
	feed.reports.Add(1)
	go func() {
		defer feed.reports.Done()
		defer func() { _ = read.Close() }()
		scanner := bufio.NewScanner(read)
		for scanner.Scan() {
			var r linuxsandbox.ReportLine
			malformed := json.Unmarshal(scanner.Bytes(), &r) != nil
			if !malformed && r.Listening != 0 {
				feed.listens(r.Listening)
				continue
			}
			if malformed || r.Unexamined || r.Operation == "" {
				feed.degrade(WitnessIncomplete)
				continue
			}
			feed.record(kernelRefusal{
				Process: r.Process, Operation: r.Operation, Target: r.Target, Count: 1,
				CreatesDirectory: r.CreatesDirectory,
			})
		}
		if scanner.Err() != nil {
			feed.degrade(WitnessIncomplete)
		}
	}()
	return write, func() { _ = write.Close() }
}

// helperRefusalFile is the refusal pipe this helper was handed, if any. It
// stays with the supervising helper: no sandboxed process inherits it.
func helperRefusalFile() *os.File {
	if helperRefusalFDArg < 0 {
		return nil
	}
	syscall.CloseOnExec(helperRefusalFDArg)
	return os.NewFile(uintptr(helperRefusalFDArg), "refusal-report")
}

type settlementPipe struct {
	once  sync.Once
	read  *os.File
	write *os.File
}

func (p *settlementPipe) closeAll() {
	if p == nil {
		return
	}
	p.once.Do(func() {
		if p.write != nil {
			_ = p.write.Close()
		}
		if p.read != nil {
			_ = p.read.Close()
		}
	})
}

var settlePipes sync.Map // *exec.Cmd -> *settlementPipe

func openSettlePipe(c Confinement) (*os.File, *settlementPipe) {
	if c.HostExecution {
		return nil, nil
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, nil
	}
	return write, &settlementPipe{read: read, write: write}
}

func bindSettlePipe(cmd *exec.Cmd, pipe *settlementPipe) func() {
	if pipe == nil {
		return func() {}
	}
	settlePipes.Store(cmd, pipe)
	return func() {
		settlePipes.Delete(cmd)
		pipe.closeAll()
	}
}

const settledCountUnavailable uint32 = 0xffffffff

// SettledProcesses reads the live processes the Linux launch helper
// ended when the launch's PID namespace tore down. Call only after cmd.Wait
// returns so every child copy of the write end is closed.
func SettledProcesses(cmd *exec.Cmd) osprocess.Ended {
	if cmd == nil {
		return osprocess.Ended{}
	}
	raw, ok := settlePipes.LoadAndDelete(cmd)
	if !ok {
		return osprocess.Ended{}
	}
	pipe := raw.(*settlementPipe)
	var ended osprocess.Ended
	pipe.once.Do(func() {
		if pipe.write != nil {
			_ = pipe.write.Close()
		}
		if pipe.read != nil {
			var buf [maxSettlement]byte // written at once, so read at once
			if n, err := pipe.read.Read(buf[:]); err == nil && n >= 4 {
				value := binary.LittleEndian.Uint32(buf[:])
				if value == settledCountUnavailable {
					slog.Warn("confined launch settled process count unavailable", "component", "sandbox")
				} else {
					ended = osprocess.Ended{Count: int(value), Names: linuxsandbox.SplitNames(buf[4:n])}
				}
			}
			_ = pipe.read.Close()
		}
	})
	return ended
}

// maxSettlement is what one atomic pipe write can hold.
const maxSettlement = 4096

func writeSettlement(fd int, ended osprocess.Ended, code int, sig syscall.Signal) {
	if fd < 0 {
		return
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "settle-report")
	defer func() { _ = f.Close() }()
	value := settledCountUnavailable
	if ended.Count >= 0 {
		value = uint32(ended.Count) // #nosec G115 -- count >= 0
	}
	buf := make([]byte, 6, maxSettlement)
	binary.LittleEndian.PutUint32(buf, value)
	buf[4], buf[5] = byte(code), byte(sig) // #nosec G115 -- the kernel supplies an eight-bit status and a signal in 0..64
	_, _ = f.Write(append(buf, linuxsandbox.JoinNames(ended.Names)...))
}

// ReportsSettlement identifies the launch by the host's pipe binding. A
// command's own arguments cannot opt in to reporting its wait status.
func ReportsSettlement(cmd *exec.Cmd) bool {
	_, ok := settlePipes.Load(cmd)
	return ok
}

// RelaySettlement lets the supervisor distinguish the sandboxed target's
// exit from a later signal to its helper. Only the helper holds the writer.
// The engine still receives what was ended through its original pipe.
func RelaySettlement(cmd *exec.Cmd) (func(int, syscall.Signal) (int, syscall.Signal), error) {
	const slot = helperSettleFD - helperProfileFD
	if !IsHelperInvocation(cmd.Args) || len(cmd.ExtraFiles) <= slot || cmd.ExtraFiles[slot] == nil {
		return nil, errors.New("missing sandbox settlement descriptor")
	}
	engine := cmd.ExtraFiles[slot]
	syscall.CloseOnExec(int(engine.Fd()))
	var ends [2]int
	if err := unix.Pipe2(ends[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, err
	}
	cmd.ExtraFiles[slot] = os.NewFile(uintptr(ends[1]), "helper-settlement")
	return func(code int, sig syscall.Signal) (int, syscall.Signal) {
		defer func() {
			_ = engine.Close()
			_ = unix.Close(ends[0])
		}()
		// An incomplete stop can leave the helper alive. Never wait for
		// its writer. A complete frame fits in one atomic pipe write.
		var frame [maxSettlement]byte
		n, err := unix.Read(ends[0], frame[:])
		if err != nil || n < 6 {
			return code, sig
		}
		_, _ = engine.Write(append(slices.Clone(frame[:4]), frame[6:n]...))
		return int(frame[4]), syscall.Signal(frame[5])
	}, nil
}
