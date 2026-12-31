//go:build unix

package osprocess

import (
	"errors"
	"syscall"
)

// RaiseNice gives process pid at least the given nice value. A process keeps a
// higher one that it inherited, since lowering it needs privilege, and one that
// has exited needs none.
func RaiseNice(pid, nice int) error {
	current, err := Nice(pid)
	if err == nil && current < nice {
		err = syscall.Setpriority(syscall.PRIO_PROCESS, pid, nice)
	}
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
