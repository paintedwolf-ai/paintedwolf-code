//go:build !linux && !darwin

package osprocess

// IsTerminal reports whether fd is backed by a real terminal.
func IsTerminal(uintptr) bool {
	return false
}
