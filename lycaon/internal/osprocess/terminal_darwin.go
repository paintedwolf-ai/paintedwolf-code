//go:build darwin

package osprocess

import "golang.org/x/sys/unix"

// IsTerminal reports whether fd is backed by a real terminal.
func IsTerminal(fd uintptr) bool {
	_, err := unix.IoctlGetTermios(int(fd), unix.TIOCGETA)
	return err == nil
}
