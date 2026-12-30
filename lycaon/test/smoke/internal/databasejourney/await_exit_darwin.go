//go:build darwin

package databasejourney

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// darwinZombieStat is XNU's SZOMB process status in kinfo_proc.kp_proc.p_stat.
const darwinZombieStat = 5

// awaitLeaderExit blocks until child pid has exited without reaping it, keeping
// its PID and process group ID reserved until group cleanup completes.
// Observation errors are returned so callers never mistake a failed kqueue or
// sysctl call for process exit.
func awaitLeaderExit(pid int) error {
	if pid <= 0 {
		return errors.New("invalid sidecar pid")
	}
	kq, err := unix.Kqueue()
	if err != nil {
		return fmt.Errorf("kqueue: %w", err)
	}
	defer func() { _ = unix.Close(kq) }()

	change := [1]unix.Kevent_t{{
		Ident:  uint64(pid),
		Filter: unix.EVFILT_PROC,
		Flags:  unix.EV_ADD | unix.EV_ENABLE | unix.EV_ONESHOT,
		Fflags: unix.NOTE_EXIT,
	}}
	var events [1]unix.Kevent_t
	n, err := unix.Kevent(kq, change[:], events[:], &unix.Timespec{})
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return nil
		}
		exited, checkErr := leaderAlreadyExited(pid)
		if checkErr != nil {
			return errors.Join(fmt.Errorf("kevent register: %w", err), checkErr)
		}
		if exited {
			return nil
		}
		return fmt.Errorf("kevent register: %w", err)
	}
	if n > 0 {
		return nil
	}
	exited, checkErr := leaderAlreadyExited(pid)
	if checkErr != nil {
		return checkErr
	}
	if exited {
		return nil
	}
	for {
		_, err = unix.Kevent(kq, nil, events[:], nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err
	}
}

func leaderAlreadyExited(pid int) (bool, error) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		if errors.Is(err, unix.ESRCH) {
			return true, nil
		}
		return false, fmt.Errorf("sysctl kern.proc.pid(%d): %w", pid, err)
	}
	if info == nil || int(info.Proc.P_pid) != pid {
		return false, fmt.Errorf("sysctl kern.proc.pid(%d): unexpected entry", pid)
	}
	return info.Proc.P_stat == darwinZombieStat, nil
}

// groupHasNoLiveMembers reports whether pgid has no non-zombie members.
// XNU's kill(-pgid, sig) returns EPERM when the only remaining member of a
// process group is an unreaped zombie leader.
func groupHasNoLiveMembers(pgid int) bool {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return errors.Is(err, unix.ESRCH)
	}
	for _, m := range members {
		if m.Proc.P_stat != darwinZombieStat {
			return false
		}
	}
	return true
}
