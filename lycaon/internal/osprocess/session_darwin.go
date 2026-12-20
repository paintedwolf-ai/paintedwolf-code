//go:build darwin

package osprocess

import "golang.org/x/sys/unix"

// SessionMembers lists every process whose session id is sid, whatever
// process group it moved itself into. The leader is included while it exists.
func SessionMembers(sid int) []int {
	members, _ := SessionMembersChecked(sid)
	return members
}

// SessionMembersChecked lists every process whose session id is sid and reports
// whether the kernel process table was read successfully.
func SessionMembersChecked(sid int) ([]int, bool) {
	if sid <= 0 {
		return nil, false
	}
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, false
	}
	var members []int
	for i := range procs {
		pid := int(procs[i].Proc.P_pid)
		if pid <= 0 {
			continue
		}
		// Another user's process answers EPERM and is not ours to signal anyway.
		if got, err := unix.Getsid(pid); err == nil && got == sid {
			members = append(members, pid)
		}
	}
	return members, true
}

// InSession reports whether inc still names a process belonging to session sid.
func InSession(inc Incarnation, sid int) bool {
	if sid <= 0 || inc.PID <= 0 || inc.Start <= 0 {
		return false
	}
	start, ok := StartTime(inc.PID)
	if !ok || start != inc.Start {
		return false
	}
	got, err := unix.Getsid(inc.PID)
	if err != nil || got != sid {
		return false
	}
	after, ok := StartTime(inc.PID)
	return ok && after == inc.Start
}
