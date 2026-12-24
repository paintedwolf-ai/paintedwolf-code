//go:build linux

package osprocess

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"syscall"
)

// SessionMembers lists every process whose session id is sid, whatever
// process group it moved itself into. The leader is included while it exists.
// The process table is read entry by entry, so a program can be missing whose
// parent started it and exited in between.
func SessionMembers(sid int) ([]Incarnation, error) {
	if sid <= 0 {
		return nil, nil
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("list session %d: %w", sid, err)
	}
	var members []Incarnation
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		record, err := readLinuxStat(pid)
		if processGone(err) || errors.Is(err, fs.ErrPermission) {
			// A hardened /proc hides other users' processes.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("list session %d: %w", sid, err)
		}
		if record.SessionID == sid {
			members = append(members, Incarnation{PID: pid, Start: int64(record.StartTime)}) // #nosec G115 -- clock ticks since boot
		}
	}
	return members, nil
}

// InSession reports whether inc is alive in session sid. A process that has left
// a session cannot return to it.
func (inc Incarnation) InSession(sid int) bool {
	record, err := readLinuxStat(inc.PID)
	return err == nil && record.SessionID == sid && record.StartTime == uint64(inc.Start) // #nosec G115 -- clock ticks since boot
}

func readLinuxStat(pid int) (LinuxStat, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return LinuxStat{}, err
	}
	record, err := ParseLinuxStat(raw)
	if err == nil && record.PID != pid {
		err = fmt.Errorf("%w: pid %d under %d", ErrInvalidLinuxStat, record.PID, pid)
	}
	return record, err
}

// processGone reports a stat read that found no process: none at the open, or
// one reaped before the read.
func processGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}
