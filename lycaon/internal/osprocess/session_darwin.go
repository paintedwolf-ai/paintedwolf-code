//go:build darwin

package osprocess

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// SessionMembers lists every process whose session id is sid, whatever
// process group it moved itself into. The leader is included while it exists.
// The process table is read first and each session after it, so a program can be
// missing whose parent started it and exited in between.
func SessionMembers(sid int) ([]Incarnation, error) {
	if sid <= 0 {
		return nil, fmt.Errorf("list session %d: %w", sid, unix.EINVAL)
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("list session %d: %w", sid, err)
	}
	var members []Incarnation
	for i := range procs {
		pid := int(procs[i].Proc.P_pid)
		if pid <= 0 {
			continue
		}
		// The only refusal is for a process that has gone.
		if got, err := unix.Getsid(pid); err == nil && got == sid {
			members = append(members, Incarnation{PID: pid, Start: darwinStart(&procs[i])})
		}
	}
	return members, nil
}

// InSession reports whether inc is alive in session sid. A process that has left
// a session cannot return to it.
func (inc Incarnation) InSession(sid int) bool {
	got, err := unix.Getsid(inc.PID)
	if err != nil || got != sid {
		return false
	}
	// Read after the session, so a later process with this PID never matches.
	start, ok := StartTime(inc.PID)
	return ok && start == inc.Start
}
