//go:build unix && !linux && (!darwin || !cgo)

package descriptors

func countNativeFDs() (map[uintptr]struct{}, bool) { return countDirectory("/dev/fd", nil) }
