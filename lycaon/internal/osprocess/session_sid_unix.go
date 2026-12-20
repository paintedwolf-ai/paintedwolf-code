//go:build linux || darwin

package osprocess

import (
	"errors"
	"syscall"
)

type sidSessionOps struct {
	listPIDs     func() ([]int, error)
	getsid       func(int) (int, error)
	probeProcess func(int) error
}

// listSessionMembersBySid scans a PID list using getsid(2) semantics,
// excluding vanished processes (ESRCH) and other users' protected processes
// (EPERM) while marking live possible members with failed lookups as
// SessionListingIncomplete.
func listSessionMembersBySid(sid int, ops sidSessionOps) ([]int, SessionListingStatus) {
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
