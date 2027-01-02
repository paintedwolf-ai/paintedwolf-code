//go:build !darwin || !cgo

package osprocess

// Origin needs a kernel that keeps who started a process after that one has ended.
func (Incarnation) Origin() (program, startedBy uint32, ok bool) { return 0, 0, false }
