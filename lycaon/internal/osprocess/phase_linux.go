//go:build linux

package osprocess

import (
	"os"
	"strconv"
)

// Phase reads the recorded process's identity and state in one lookup.
func (inc Incarnation) Phase() Phase {
	if inc.PID <= 0 || inc.Start <= 0 {
		return PhaseGone
	}
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(inc.PID) + "/stat")
	if err != nil {
		return PhaseGone
	}
	record, err := ParseLinuxStat(raw)
	if err != nil || record.PID != inc.PID || record.StartTime != uint64(inc.Start) {
		return PhaseGone
	}
	switch record.State {
	case 'T':
		return PhaseStopped
	case 'Z', 'X':
		return PhaseExited
	default:
		return PhaseRunning
	}
}
