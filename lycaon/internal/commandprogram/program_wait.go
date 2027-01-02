package commandprogram

import (
	"context"
	"time"
)

// WaitState is what a program waits on while every live statement and job is
// blocked: a timer, exact job handles, the host's records, or several of them. The evaluator derives it from
// its own and supervision state, never from the program's text.
type WaitState struct {
	process bool
	// Statement is the waiting statement's source text; it names the wait.
	Statement string
	// Until is the earliest timer wake. Zero means no timer wakes it.
	Until time.Time
	// Jobs are the session job handles whose settlement wakes the program.
	Jobs []string
	// Records holds while a change of the host's records can wake the program.
	Records bool
	// Relations are the relations whose records those are.
	Relations []string
	// Workers holds if those records are about the session's workers.
	Workers bool
	// Resume plans how to continue the program if the host loses it in this
	// wait. It may be called only while the wait still holds the program.
	Resume func() ResumePlan
}

// HostWait reports whether the wait ends by a host-owned condition (records or
// a job) rather than the program's own work or sleep.
func (s WaitState) HostWait() bool {
	return s.Records || len(s.Jobs) > 0
}

// ProgramWaits receives a program's wait states. Block records that the
// program is blocked until the returned unblock runs. It refuses, before the
// program blocks, a wait that cannot complete within the program's bound.
type ProgramWaits interface {
	Block(ctx context.Context, state WaitState) (unblock func(), err error)
}

// Clock is the time source program waits are computed on.
type Clock interface {
	Now() time.Time
	// AfterFunc runs f once d has passed; stop cancels it and reports whether
	// it did so before f ran.
	AfterFunc(d time.Duration, f func()) (stop func() bool)
}

// SystemClock is the host's wall clock.
func SystemClock() Clock { return systemClock{} }

type systemClock struct{}

func (systemClock) Now() time.Time { return time.Now() }

func (systemClock) AfterFunc(d time.Duration, f func()) func() bool {
	return time.AfterFunc(d, f).Stop
}
