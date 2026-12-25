package osprocess

// Incarnation pairs a process ID with the kernel start timestamp that
// distinguishes it from later processes assigned the same PID.
type Incarnation struct {
	PID   int
	Start int64
}

// StartedBefore keeps the processes that provably started before then, a value of
// StartNow. A start that cannot be told apart from it counts as later.
func StartedBefore(processes []Incarnation, then int64) []Incarnation {
	var earlier []Incarnation
	for _, inc := range processes {
		if inc.Start < then {
			earlier = append(earlier, inc)
		}
	}
	return earlier
}

// IncarnationOf captures the current kernel identity of pid.
func IncarnationOf(pid int) (Incarnation, bool) {
	start, ok := StartTime(pid)
	if !ok || start <= 0 {
		return Incarnation{}, false
	}
	return Incarnation{PID: pid, Start: start}, true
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
