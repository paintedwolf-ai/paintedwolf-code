//go:build linux

package osprocess

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

type linuxSessionOps struct {
	readProcNames func() ([]string, error)
	readStat      func(int) ([]byte, error)
	probeProcess  func(int) error
}

func defaultLinuxSessionOps() linuxSessionOps {
	return linuxSessionOps{
		readProcNames: func() ([]string, error) {
			entries, err := os.ReadDir("/proc")
			if err != nil {
				return nil, err
			}
			names := make([]string, len(entries))
			for i, entry := range entries {
				names[i] = entry.Name()
			}
			return names, nil
		},
		readStat: func(pid int) ([]byte, error) {
			return os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		},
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
// whether the /proc scan was complete, incomplete for at least one live
// possible member, or failed to read the process table.
func SessionMembersChecked(sid int) ([]int, SessionListingStatus) {
	return listSessionMembersLinux(sid, defaultLinuxSessionOps())
}

func listSessionMembersLinux(sid int, ops linuxSessionOps) ([]int, SessionListingStatus) {
	if sid <= 0 {
		return nil, SessionListingFailed
	}
	names, err := ops.readProcNames()
	if err != nil {
		return nil, SessionListingFailed
	}
	var members []int
	incomplete := false
	for _, name := range names {
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		raw, err := ops.readStat(pid)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
				continue
			}
			if isPossibleUnreadableMember(ops.probeProcess, pid) {
				incomplete = true
			}
			continue
		}
		record, err := ParseLinuxStat(raw)
		if err != nil || record.PID != pid {
			if isPossibleUnreadableMember(ops.probeProcess, pid) {
				incomplete = true
			}
			continue
		}
		if record.SessionID == sid {
			members = append(members, pid)
		}
	}
	if incomplete {
		return members, SessionListingIncomplete
	}
	return members, SessionListingComplete
}

// isPossibleUnreadableMember reports whether a PID whose /proc/<pid>/stat
// entry could not be read or parsed might still be one of our live processes.
// Vanished processes (ESRCH) and other users' protected processes (EPERM) are
// excluded.
func isPossibleUnreadableMember(probe func(int) error, pid int) bool {
	err := probe(pid)
	return !errors.Is(err, syscall.ESRCH) && !errors.Is(err, syscall.EPERM)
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
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || !Alive(pid) {
			return Incarnation{}, SessionMemberAbsentOrReplaced
		}
		return Incarnation{}, SessionMemberUncertain
	}
	record, err := ParseLinuxStat(raw)
	if err != nil || record.PID != pid || record.StartTime > 1<<63-1 {
		return Incarnation{}, SessionMemberUncertain
	}
	if record.SessionID != sid {
		return Incarnation{}, SessionMemberAbsentOrReplaced
	}
	return Incarnation{PID: pid, Start: int64(record.StartTime)}, SessionMemberVerified
}
