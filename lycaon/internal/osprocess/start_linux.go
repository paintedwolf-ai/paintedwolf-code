//go:build linux

package osprocess

import (
	"fmt"
	"os"
)

// Identify names the process at pid by its start in clock ticks since boot. It
// answers os.ErrProcessDone only when nothing is there, and ErrUnidentified with
// the cause when that cannot be told.
func Identify(pid int) (Incarnation, error) {
	if pid <= 0 {
		return Incarnation{}, fmt.Errorf("%w: process ID %d", ErrUnidentified, pid)
	}
	record, err := readLinuxStat(pid)
	return identityOf(record, err, func() bool { return Alive(pid) })
}

// identityOf judges what a look at a process's record found. A /proc that hides
// other users' processes has no record of one that still answers.
func identityOf(record LinuxStat, err error, answers func() bool) (Incarnation, error) {
	switch {
	case processGone(err) && !answers():
		return Incarnation{}, os.ErrProcessDone
	case err != nil:
		return Incarnation{}, fmt.Errorf("%w: %w", ErrUnidentified, err)
	case record.StartTime == 0 || record.StartTime > 1<<63-1:
		return Incarnation{}, fmt.Errorf("%w: start time %d", ErrUnidentified, record.StartTime)
	}
	return record.incarnation(), nil
}

// CommandName returns the kernel-recorded executable name of pid.
func CommandName(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	record, err := readLinuxStat(pid)
	if err != nil {
		return "", false
	}
	return record.Command, record.Command != ""
}
