//go:build linux

package osprocess

import (
	"errors"
	"os"
	"strconv"
	"syscall"
)

var errInvalidProcStat = errors.New("invalid /proc stat record")

func defaultLinuxSessionOps() sessionScanOps {
	return sessionScanOps{
		listPIDs: func() ([]int, error) {
			entries, err := os.ReadDir("/proc")
			if err != nil {
				return nil, err
			}
			pids := make([]int, 0, len(entries))
			for _, entry := range entries {
				pid, err := strconv.Atoi(entry.Name())
				if err != nil || pid <= 0 {
					continue
				}
				pids = append(pids, pid)
			}
			return pids, nil
		},
		sessionOf: func(pid int) (int, error) {
			return linuxSessionOf(func(p int) ([]byte, error) {
				return os.ReadFile("/proc/" + strconv.Itoa(p) + "/stat")
			}, pid)
		},
		probeProcess: func(pid int) error {
			return syscall.Kill(pid, 0)
		},
	}
}

func linuxSessionOf(readStat func(int) ([]byte, error), pid int) (int, error) {
	raw, err := readStat(pid)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, syscall.ESRCH
		}
		return 0, err
	}
	record, err := ParseLinuxStat(raw)
	if err != nil || record.PID != pid {
		return 0, errInvalidProcStat
	}
	return record.SessionID, nil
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
	return listSessionMembersWithOps(sid, defaultLinuxSessionOps())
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
