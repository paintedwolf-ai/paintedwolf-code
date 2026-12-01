//go:build unix && !linux && (!darwin || !cgo)

package descriptors

func countNativeFDs() (int, bool) { return countDirectory("/dev/fd") }
