//go:build darwin

package osprocess

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// Identify names the process at pid by its start in microseconds since the
// epoch. It answers os.ErrProcessDone only when nothing is there, and
// ErrUnidentified with the cause when that cannot be told.
func Identify(pid int) (Incarnation, error) {
	if pid <= 0 {
		return Incarnation{}, fmt.Errorf("%w: process ID %d", ErrUnidentified, pid)
	}
	info, err := darwinProcess(pid)
	if err != nil {
		return Incarnation{}, err
	}
	return Incarnation{PID: pid, Start: darwinStart(info)}, nil
}

// darwinProcess reads the process table's row for pid.
func darwinProcess(pid int) (*unix.KinfoProc, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	switch {
	case errors.Is(err, unix.EIO):
		return nil, os.ErrProcessDone // an empty answer: no process has the PID
	case err != nil:
		return nil, fmt.Errorf("%w: %w", ErrUnidentified, err)
	case int(info.Proc.P_pid) != pid || darwinStart(info) <= 0:
		return nil, fmt.Errorf("%w: the kernel's answer names process %d", ErrUnidentified, info.Proc.P_pid)
	}
	return info, nil
}

func darwinStart(info *unix.KinfoProc) int64 {
	start := info.Proc.P_starttime
	return int64(start.Sec)*1_000_000 + int64(start.Usec)
}

// CommandName returns the kernel-recorded executable name of pid.
func CommandName(pid int) (string, bool) {
	if pid <= 0 {
		return "", false
	}
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info == nil || int(info.Proc.P_pid) != pid {
		return "", false
	}
	name := unix.ByteSliceToString(info.Proc.P_comm[:])
	return name, name != ""
}
