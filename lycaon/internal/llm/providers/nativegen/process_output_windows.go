//go:build windows

package nativegen

// readAvailable is never reached: Windows pipes have no read deadlines.
func readAvailable(uintptr, []byte) (int, error) { return 0, nil }
