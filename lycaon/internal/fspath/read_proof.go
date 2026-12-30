package fspath

import "context"

// DiskReadProof records the file observation taken before and after reading
// an open file descriptor, along with whether the file's change floor settled.
type DiskReadProof struct {
	Observation FileObservation
	Settled     bool
	Stable      bool
}

type diskReadObserverKey struct{}

// WithDiskReadObserver attaches a callback that receives the file-change proof
// recorded on an open file descriptor during a disk read.
func WithDiskReadObserver(ctx context.Context, fn func(DiskReadProof)) context.Context {
	if fn == nil {
		return ctx
	}
	return context.WithValue(ctx, diskReadObserverKey{}, fn)
}

// DiskReadObserverFromContext returns the attached disk-read observer, if any.
func DiskReadObserverFromContext(ctx context.Context) func(DiskReadProof) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(diskReadObserverKey{}).(func(DiskReadProof))
	return fn
}
