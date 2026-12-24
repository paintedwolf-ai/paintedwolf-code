//go:build unix && !linux

package osprocess

import "syscall"

// Nice reads a process's nice value.
func Nice(pid int) (int, error) {
	return syscall.Getpriority(syscall.PRIO_PROCESS, pid)
}
