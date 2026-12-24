//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/workcount"
)

// sessionEndLimit bounds the end of sessions that keep a member, such as one the
// kernel has blocked in a device or one that starts programs faster than they end.
const sessionEndLimit = 2 * time.Second

const sessionEndPoll = 5 * time.Millisecond

type sessionOps struct {
	sessionMembers   func(int) ([]osprocess.Incarnation, error)
	inSession        func(osprocess.Incarnation, int) bool
	incarnationOf    func(int) (osprocess.Incarnation, bool)
	incarnationAlive func(osprocess.Incarnation) bool
	phase            func(osprocess.Incarnation) osprocess.Phase
	signalProcess    func(osprocess.Incarnation, syscall.Signal) error
	endLimit         time.Duration
}

func defaultSessionOps() sessionOps {
	return sessionOps{
		sessionMembers:   osprocess.SessionMembers,
		inSession:        osprocess.Incarnation.InSession,
		incarnationOf:    osprocess.IncarnationOf,
		incarnationAlive: osprocess.Incarnation.Alive,
		phase:            osprocess.Incarnation.Phase,
		signalProcess:    osprocess.Signal,
		endLimit:         sessionEndLimit,
	}
}

// sessionEnd kills every member of one session. A member can start a program
// after it was listed and before its signal arrives, so listing and killing
// repeat until a listing made after every known member had ended finds no other.
//
// A listing counts only while the session ID stays reserved. An exited leader
// that nobody has reaped reserves it: held says the caller has one. Otherwise a
// known member that is still in the session after the listing has reserved it
// throughout, since none can return to a session it left. That keeper is stopped
// and killed last. With no member left in the session its ID may name another
// one, so only the known members are killed, by their own identity.
//
// Two programs can escape the last listing: one whose unknown parent started it
// and exited while the listing was made, and one that a member was starting on
// another thread when it was stopped.
type sessionEnd struct {
	ops  sessionOps
	sid  int
	held bool
	// known members stay known by incarnation, whatever session they move to.
	known   []osprocess.Incarnation
	refused map[osprocess.Incarnation]error
	killed  []osprocess.Incarnation
	failed  error
}

func (ops sessionOps) newSessionEnd(sid int, held bool, known []osprocess.Incarnation) *sessionEnd {
	return &sessionEnd{ops: ops, sid: sid, held: held, known: slices.Clone(known), refused: map[osprocess.Incarnation]error{}}
}

// run ends the session beside the others and reports what it could not end.
func (e *sessionEnd) run(others ...*sessionEnd) error {
	pending := append([]*sessionEnd{e}, others...)
	deadline := time.Now().Add(e.ops.endLimit)
	for {
		if pending = slices.DeleteFunc(pending, (*sessionEnd).step); len(pending) == 0 {
			break
		}
		if time.Now().After(deadline) {
			for _, end := range pending {
				end.giveUp()
			}
			break
		}
		workcount.Polled(context.Background(), "exec.endSession")
		time.Sleep(sessionEndPoll)
	}
	return e.err()
}

// step lists and signals once, and reports whether nothing more can be done.
func (e *sessionEnd) step() bool {
	before := e.live()
	keeper, kept := e.keeper(before)
	if !e.held && !kept {
		e.signalAll(before, syscall.SIGKILL)
		return len(before) == 0
	}
	if err := e.list(keeper); err != nil {
		e.failed = err
		e.signalAll(e.live(), syscall.SIGKILL)
		return true
	}
	if e.held {
		members := e.live()
		e.signalAll(members, syscall.SIGKILL)
		return len(before) == 0 && len(members) == 0
	}
	if e.ops.phase(keeper) != osprocess.PhaseStopped {
		// Nobody else is killed yet: should the keeper go first, another takes over.
		e.signal(keeper, syscall.SIGSTOP)
		return false
	}
	others := slices.DeleteFunc(e.live(), func(inc osprocess.Incarnation) bool { return inc == keeper })
	if len(before) == 1 && len(others) == 0 {
		others = before
	}
	e.signalAll(others, syscall.SIGKILL)
	return false
}

// giveUp stops every member before it lists and kills once more, so none of
// them starts another program in between.
func (e *sessionEnd) giveUp() {
	e.failed = fmt.Errorf("the programs of session %d did not end in time", e.sid)
	e.signalAll(e.live(), syscall.SIGSTOP)
	keeper, kept := e.keeper(e.live())
	if e.held || kept {
		if err := e.list(keeper); err != nil {
			e.failed = errors.Join(e.failed, err)
		}
	}
	e.signalAll(e.live(), syscall.SIGKILL)
}

// finishing reports whether a member asked to exit is still running. A member
// it has not seen before is asked now.
func (e *sessionEnd) finishing() bool {
	if len(e.live()) > 0 {
		return true
	}
	if !e.held || e.list(osprocess.Incarnation{}) != nil {
		return false
	}
	members := e.live()
	e.signalAll(members, syscall.SIGTERM)
	return len(members) > 0
}

func (e *sessionEnd) keeper(members []osprocess.Incarnation) (osprocess.Incarnation, bool) {
	for _, inc := range members {
		if e.ops.inSession(inc, e.sid) {
			return inc, true
		}
	}
	return osprocess.Incarnation{}, false
}

// live returns the known members that may still run and accept our signals.
func (e *sessionEnd) live() []osprocess.Incarnation {
	var members []osprocess.Incarnation
	for _, inc := range e.known {
		if e.refused[inc] == nil && e.mayRun(inc) {
			members = append(members, inc)
		}
	}
	return members
}

func (e *sessionEnd) mayRun(inc osprocess.Incarnation) bool {
	phase := e.ops.phase(inc)
	return phase != osprocess.PhaseGone && phase != osprocess.PhaseExited
}

// list adds the session's members if the listing counts.
func (e *sessionEnd) list(keeper osprocess.Incarnation) error {
	members, err := e.ops.sessionMembers(e.sid)
	if err != nil {
		return err
	}
	if !e.held && !e.ops.inSession(keeper, e.sid) {
		return nil
	}
	for _, inc := range members {
		if !e.held || inc.PID != e.sid {
			e.known = appendIncarnation(e.known, inc)
		}
	}
	return nil
}

func (e *sessionEnd) signalAll(members []osprocess.Incarnation, sig syscall.Signal) {
	for _, inc := range members {
		e.signal(inc, sig)
	}
}

func (e *sessionEnd) signal(inc osprocess.Incarnation, sig syscall.Signal) {
	err := e.ops.signalProcess(inc, sig)
	if errors.Is(err, syscall.EPERM) {
		e.refused[inc] = fmt.Errorf("stop process %d: %w", inc.PID, err)
	}
	if err == nil && sig == syscall.SIGKILL {
		e.killed = appendIncarnation(e.killed, inc)
	}
}

// err names what the end left running, or could not look for.
func (e *sessionEnd) err() error {
	cause := e.failed
	for _, inc := range e.known {
		if refusal := e.refused[inc]; refusal != nil && e.mayRun(inc) {
			cause = errors.Join(cause, refusal)
		}
	}
	if cause == nil {
		return nil
	}
	return fmt.Errorf("%w: %w", ErrStopIncomplete, cause)
}
