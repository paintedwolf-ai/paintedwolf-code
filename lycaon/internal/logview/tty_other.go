//go:build !linux && !darwin

package logview

func isTerminalFD(uintptr) bool {
	return false
}
