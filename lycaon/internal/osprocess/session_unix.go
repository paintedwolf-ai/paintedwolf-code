//go:build linux || darwin

package osprocess

import (
	"errors"
	"syscall"
)

type sessionScanOps struct {
	listPIDs     func() ([]int, error)
	sessionOf    func(int) (int, error)
	probeProcess func(int) error
}

// listSessionMembersWithOps scans the process table via ops, returning every
// PID whose session ID matches sid. Vanished processes (ESRCH) and other
// users' protected processes (EPERM) are excluded; any other per-entry failure
// on a live possible member marks the listing SessionListingIncomplete while
// preserving all verified matches.
func listSessionMembersWithOps(sid int, ops sessionScanOps) ([]int, SessionListingStatus) {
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
		got, err := ops.sessionOf(pid)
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
