//go:build unix && !linux

package descriptors

func markAllCloseOnExec([]int) bool { return false }
