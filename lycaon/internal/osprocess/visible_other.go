//go:build !linux

package osprocess

// EveryoneListed returns nil: here a listing shows the processes of every user.
func EveryoneListed() error { return nil }
