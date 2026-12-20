//go:build darwin

package osprocess

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

type darwinSessionOps struct {
	listPIDs     func() ([]int, error)
	getsid       func(int) (int, error)
	probeProcess func(int) error
}

func defaultDarwinSessionOps() darwinSessionOps {
	return darwinSessionOps{
		listPIDs: func() ([]int, error) {
			procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
			if err != nil {
				return nil, err
			}
			pids := make([]int, len(procs))
			for i := range procs {
				pids[i] = int(procs[i].Proc.P_pid)
			}
			return pids, nil
		},
		getsid: unix.Getsid,
		probeProcess: func(pid int) error {
			return syscall.Kill(pid, 0)
		},
	}
}

// SessionMembers lists every process whose session id is sid, whatever
// process group it moved itself into. The leader is included while it exists.
func SessionMembers(sid int) []int {
	members, _ := SessionMembersChecked(sid)
	return members
}

// SessionMembersChecked lists every process whose session id is sid and reports
// whether the kernel process-table scan was complete, incomplete for at least
// one live possible member, or failed to read the process table.
func SessionMembersChecked(sid int) ([]int, SessionListingStatus) {
	return listSessionMembersDarwin(sid, defaultDarwinSessionOps())
}

func listSessionMembersDarwin(sid int, ops darwinSessionOps) ([]int, SessionListingStatus) {
	if sid <= 0 {
		return nil, SessionListingFailed
	}
	pids, err := ops.listPIDs()
	if err != nil {
		return nil, SessionListingFailed
	}
	var members []int
	incomplete := false
	for _, pid := range pids {
		if pid <= 0 {
			continue
		}
		got, err := ops.getsid(pid)
		if err != nil {
			if errors.Is(err, syscall.ESRCH) {
				continue
			}
			probeErr := ops.probeProcess(pid)
			if !errors.Is(probeErr, syscall.ESRCH) && !errors.Is(probeErr, syscall.EPERM) {
				incomplete = true
			}
			continue
		}
		if got == sid {
			members = append(members, pid)
		}
	}
	if incomplete {
		return members, SessionListingIncomplete
	}
	return members, SessionListingComplete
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
