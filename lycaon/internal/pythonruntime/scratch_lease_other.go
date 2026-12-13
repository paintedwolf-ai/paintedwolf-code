//go:build !unix

package pythonruntime

type scratchLease struct{}

func acquireScratchLease(string) (*scratchLease, error) { return &scratchLease{}, nil }
func (*scratchLease) Release()                          {}
func isScratchDirLeaseHeld(string) bool                 { return false }
