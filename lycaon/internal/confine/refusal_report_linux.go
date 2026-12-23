//go:build linux

package confine

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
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

func newRefusalSource(string, ProcessTracker) refusalSource { return nil }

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
			var r linuxsandbox.Refusal
			if json.Unmarshal(scanner.Bytes(), &r) != nil || r.Unexamined || r.Operation == "" {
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

// SettledProcesses reads the count of live processes the Linux launch helper
// ended when the launch's PID namespace tore down. Call only after cmd.Wait
// returns so every child copy of the write end is closed.
func SettledProcesses(cmd *exec.Cmd) int {
	if cmd == nil {
		return 0
	}
	raw, ok := settlePipes.LoadAndDelete(cmd)
	if !ok {
		return 0
	}
	pipe := raw.(*settlementPipe)
	var count int
	pipe.once.Do(func() {
		if pipe.write != nil {
			_ = pipe.write.Close()
		}
		if pipe.read != nil {
			var buf [4]byte
			if _, err := io.ReadFull(pipe.read, buf[:]); err == nil {
				value := binary.LittleEndian.Uint32(buf[:])
				if value == settledCountUnavailable {
					slog.Warn("confined launch settled process count unavailable", "component", "sandbox")
				} else {
					count = int(value)
				}
			}
			_ = pipe.read.Close()
		}
	})
	return count
}

func writeSettledCount(count int) {
	if helperSettleFDArg < 0 {
		return
	}
	syscall.CloseOnExec(helperSettleFDArg)
	f := os.NewFile(uintptr(helperSettleFDArg), "settle-report")
	defer func() { _ = f.Close() }()
	var value uint32
	if count < 0 {
		value = settledCountUnavailable
	} else {
		value = uint32(count) // #nosec G115 -- count >= 0
	}
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], value)
	_, _ = f.Write(buf[:])
}
