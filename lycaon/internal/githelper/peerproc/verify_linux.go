//go:build linux

// Package peerproc verifies Linux Git helper peer identity and ancestry from
// /proc without importing net or runtime/cgo, so launchguard can share it.
package peerproc

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// maxAncestry bounds the parent walk from the helper to the served process.
const maxAncestry = 16

// Verify confirms that peer is running the expected helper executable, descends
// from gitBinary under the served process incarnation (servedPID, servedStart),
// and did not exit or recycle its PID during verification.
func Verify(peer, servedPID int, servedStart int64, helper, gitBinary string) error {
	if peer <= 0 || servedPID <= 0 || servedStart <= 0 || helper == "" || gitBinary == "" {
		return errors.New("git helper peer verification requires valid identities")
	}
	started, ok := osprocess.StartTime(peer)
	if !ok {
		return errors.New("git helper peer is not running")
	}
	if exe, err := processExecutable(peer); err != nil || !sameFile(exe, helper) {
		return errors.New("git helper peer is not this executable")
	}
	if err := descendsFromServedGit(peer, gitBinary, servedPID, servedStart); err != nil {
		return err
	}
	if current, ok := osprocess.StartTime(peer); !ok || current != started {
		return errors.New("git helper peer exited during verification")
	}
	return nil
}

func descendsFromServedGit(peer int, gitBinary string, servedPID int, servedStart int64) error {
	sawGit := false
	pid, err := parentProcess(peer)
	for hops := 0; err == nil && pid > 1 && hops < maxAncestry; hops++ {
		if exe, exeErr := processExecutable(pid); exeErr == nil && sameFile(exe, gitBinary) {
			sawGit = true
		}
		if pid == servedPID {
			start, ok := osprocess.StartTime(pid)
			if ok && start == servedStart && sawGit {
				return nil
			}
			break
		}
		pid, err = parentProcess(pid)
	}
	return errors.New("git helper peer does not descend from the served git process")
}

func processExecutable(pid int) (string, error) {
	return os.Readlink(filepath.Join("/proc", strconv.Itoa(pid), "exe"))
}

func parentProcess(pid int) (int, error) {
	raw, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	record, err := osprocess.ParseLinuxStat(raw)
	if err != nil {
		return 0, err
	}
	if record.PID != pid {
		return 0, errors.New("process record names a different pid")
	}
	return record.ParentPID, nil
}

func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	infoA, errA := os.Stat(a)
	infoB, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(infoA, infoB)
}
