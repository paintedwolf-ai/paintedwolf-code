package osprocess

import (
	"errors"
	"os"
)

// Incarnation pairs a process ID with the kernel start timestamp that
// distinguishes it from later processes assigned the same PID.
type Incarnation struct {
	PID   int
	Start int64
}

// IncarnationOf captures the current kernel identity of pid. Identify says why
// there is none.
func IncarnationOf(pid int) (Incarnation, bool) {
	inc, err := Identify(pid)
	return inc, err == nil
}

// StartTime is the start of the current incarnation of pid. A reused pid reports
// a later start, so equality proves the same process.
func StartTime(pid int) (int64, bool) {
	inc, err := Identify(pid)
	return inc.Start, err == nil
}

// Ended reports that no program can run at pid any more: nothing is there, or
// only a process whose parent has yet to collect it.
func Ended(pid int) bool {
	inc, err := Identify(pid)
	if err != nil {
		return errors.Is(err, os.ErrProcessDone)
	}
	return !inc.Phase().MayRun()
}

// Alive reports whether inc still names a running process with the recorded
// start timestamp.
func (inc Incarnation) Alive() bool {
	if inc.PID <= 0 || inc.Start <= 0 {
		return false
	}
	start, ok := StartTime(inc.PID)
	return ok && start == inc.Start && Alive(inc.PID)
}

// Ended requires positive evidence the recorded process no longer exists: nothing
// answers at the PID, or a later process reused it. An unreadable start time on a
// PID that still answers proves nothing and reports false.
func (inc Incarnation) Ended() bool {
	if inc.PID <= 0 || inc.Start <= 0 {
		return false
	}
	start, ok := StartTime(inc.PID)
	if ok {
		return start != inc.Start
	}
	return !Alive(inc.PID)
}
