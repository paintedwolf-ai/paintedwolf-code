//go:build darwin

package osprocess

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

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
	found, status := InspectSessionMember(inc.PID, sid)
	return status == SessionMemberVerified && found == inc
}

// InspectSessionMember binds a candidate PID listed in session sid and
// distinguishes a verified member from a known exit/replacement or an
// uncertain inspection failure.
func InspectSessionMember(pid, sid int) (Incarnation, SessionInspection) {
	if pid <= 0 || sid <= 0 {
		return Incarnation{}, SessionMemberAbsentOrReplaced
	}
	start, ok := StartTime(pid)
	if !ok {
		if !Alive(pid) {
			return Incarnation{}, SessionMemberAbsentOrReplaced
		}
		return Incarnation{}, SessionMemberUncertain
	}
	got, err := unix.Getsid(pid)
	if err != nil {
		if errors.Is(err, syscall.ESRCH) || !Alive(pid) {
			return Incarnation{}, SessionMemberAbsentOrReplaced
		}
		return Incarnation{}, SessionMemberUncertain
	}
	if got != sid {
		return Incarnation{}, SessionMemberAbsentOrReplaced
	}
	after, ok := StartTime(pid)
	if !ok {
		if !Alive(pid) {
			return Incarnation{}, SessionMemberAbsentOrReplaced
		}
		return Incarnation{}, SessionMemberUncertain
	}
	if after != start {
		return Incarnation{}, SessionMemberAbsentOrReplaced
	}
	return Incarnation{PID: pid, Start: start}, SessionMemberVerified
}
