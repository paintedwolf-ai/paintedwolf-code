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
// parent started it and exited in between. An error says that members can be
// missing; those it could read are listed all the same.
func SessionMembers(sid int) ([]Incarnation, error) {
	if sid <= 0 {
		return nil, fmt.Errorf("list session %d: %w", sid, syscall.EINVAL)
	}
	table, err := readLinuxProcesses()
	if err != nil {
		err = fmt.Errorf("list session %d: %w", sid, err)
	}
	var members []Incarnation
	for _, record := range table {
		if record.SessionID == sid {
			members = append(members, record.incarnation())
		}
	}
	return members, err
}

// Descendants lists every process below root, whatever session it is in. A
// program can be missing whose parent exited while the table was read. An error
// says that others can be missing too.
func Descendants(root int) ([]Incarnation, error) {
	table, err := readLinuxProcesses()
	if err != nil {
		err = fmt.Errorf("list the processes below %d: %w", root, err)
	}
	children := map[int][]LinuxStat{}
	for _, record := range table {
		children[record.ParentPID] = append(children[record.ParentPID], record)
	}
	var found []Incarnation
	parents, seen := []int{root}, map[int]bool{root: true}
	for len(parents) > 0 {
		parent := parents[0]
		parents = parents[1:]
		for _, child := range children[parent] {
			if !seen[child.PID] {
				seen[child.PID] = true
				parents = append(parents, child.PID)
				found = append(found, child.incarnation())
			}
		}
	}
	return found, err
}

func (record LinuxStat) incarnation() Incarnation {
	return Incarnation{PID: record.PID, Start: int64(record.StartTime)} // #nosec G115 -- clock ticks since boot
}

func readLinuxProcesses() ([]LinuxStat, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, entry := range entries {
		if pid, err := strconv.Atoi(entry.Name()); err == nil && pid > 0 {
			pids = append(pids, pid)
		}
	}
	return linuxTable(pids, readLinuxStat)
}

// linuxTable reads the record of each process. An unreadable record costs that
// process alone, and the first one is the error.
func linuxTable(pids []int, read func(pid int) (LinuxStat, error)) ([]LinuxStat, error) {
	var table []LinuxStat
	var unread error
	for _, pid := range pids {
		record, err := read(pid)
		switch {
		case err == nil:
			table = append(table, record)
		case processGone(err), errors.Is(err, fs.ErrPermission):
			// A hardened /proc hides other users' processes.
		case unread == nil:
			unread = fmt.Errorf("read process %d: %w", pid, err)
		}
	}
	return table, unread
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
