package osprocess

import "golang.org/x/sys/unix"

// openExit returns a descriptor that becomes readable when pid ends.
func openExit(pid int) (int, error) { return unix.PidfdOpen(pid, 0) }
