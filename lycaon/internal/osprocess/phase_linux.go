//go:build linux

package osprocess

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 {
		return PhaseGone
	}
	record, err := readLinuxStat(inc.PID)
	return phaseOf(inc, record, err, Alive, threadsPhase)
}

// phaseOf judges what a look at inc's record found. A /proc that hides other
// users' processes has no record of a process that still answers. The recorded state
// is the first thread's; once that has ended, threads judges the others.
func phaseOf(inc Incarnation, record LinuxStat, err error, answers func(pid int) bool, threads func(pid int) Phase) Phase {
	if processGone(err) && !answers(inc.PID) {
		return PhaseGone
	}
	if err != nil || inc.Start <= 0 {
		return PhaseUnknown
	}
	if record.StartTime != uint64(inc.Start) { // #nosec G115 -- clock ticks since boot
		return PhaseGone
	}
	switch record.State {
	case 'T', 't':
		return PhaseStopped
	case 'Z', 'X', 'x':
		if record.Threads > 1 {
			return threads(inc.PID)
		}
		return PhaseExited
	default:
		return PhaseRunning
	}
}

// threadsPhase judges a process by the threads that outlive its first one. It is
// stopped only if each of them is known to be.
func threadsPhase(pid int) Phase {
	folder := fmt.Sprintf("/proc/%d/task", pid)
	threads, err := os.ReadDir(folder)
	if err != nil {
		return PhaseRunning
	}
	phase := PhaseRunning
	for _, thread := range threads {
		raw, err := os.ReadFile(filepath.Join(folder, thread.Name(), "stat"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
			continue
		}
		record, parseErr := ParseLinuxStat(raw)
		if err != nil || parseErr != nil {
			return PhaseRunning
		}
		switch record.State {
		case 'T', 't':
			phase = PhaseStopped
		case 'Z', 'X', 'x':
		default:
			return PhaseRunning
		}
	}
	return phase
}
