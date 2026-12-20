//go:build linux

package osprocess

import (
	"os"
	"strconv"
)

// SessionMembers lists every process whose session id is sid, whatever
// process group it moved itself into. The leader is included while it exists.
func SessionMembers(sid int) []int {
	members, _ := SessionMembersChecked(sid)
	return members
}

// SessionMembersChecked lists every process whose session id is sid and reports
// whether the /proc process table was read successfully.
func SessionMembersChecked(sid int) ([]int, bool) {
	if sid <= 0 {
		return nil, false
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, false
	}
	var members []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		if sessionOf(pid) == sid {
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
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(inc.PID) + "/stat")
	if err != nil {
		return false
	}
	record, err := ParseLinuxStat(raw)
	if err != nil || record.PID != inc.PID || record.StartTime > 1<<63-1 {
		return false
	}
	return int64(record.StartTime) == inc.Start && record.SessionID == sid
}

// sessionOf reads field 6 (session) of /proc/<pid>/stat, or 0 when the
// process is gone.
func sessionOf(pid int) int {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0
	}
	record, err := ParseLinuxStat(raw)
	if err != nil || record.PID != pid {
		return 0
	}
	return record.SessionID
}
