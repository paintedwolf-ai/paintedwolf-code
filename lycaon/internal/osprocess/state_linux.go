//go:build linux

package osprocess

import (
	"errors"
	"os"
	"strconv"
)

// StateOf reports the kernel scheduling state of inc on Linux.
func StateOf(inc Incarnation) ProcessState {
	if inc.PID <= 0 || inc.Start <= 0 {
		return StateExited
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(inc.PID) + "/stat")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || !Alive(inc.PID) {
			return StateExited
		}
		return StateUnknown
	}
	record, err := ParseLinuxStat(raw)
	if err != nil || record.PID != inc.PID || record.StartTime > 1<<63-1 {
		return StateUnknown
	}
	if int64(record.StartTime) != inc.Start {
		return StateExited
	}
	switch record.State {
	case 'T', 't':
		return StateStopped
	case 'Z', 'X', 'x':
		return StateExited
	default:
		return StateRunning
	}
}
