//go:build unix

package exec

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/workcount"
)

// sessionEndLimit bounds the end of sessions that keep a member, such as one the
// kernel has blocked in a device or one that starts programs faster than they end.
const sessionEndLimit = 2 * time.Second

const sessionEndPoll = 5 * time.Millisecond

type sessionOps struct {
	sessionMembers func(int) ([]osprocess.Incarnation, error)
	inSession      func(osprocess.Incarnation, int) bool
	incarnationOf  func(int) (osprocess.Incarnation, bool)
	phase          func(osprocess.Incarnation) osprocess.Phase
	signalProcess  func(osprocess.Incarnation, syscall.Signal) error
	// origin is the kernel's number for a program and for the one that started it,
	// where the kernel tells.
	origin func(osprocess.Incarnation) (program, startedBy uint32, ok bool)
	// childless reports that the kernel knows no process below the caller any
	// more. It is nil where the programs are not the caller's own children.
	childless func() bool
	endLimit  time.Duration
}

func defaultSessionOps() sessionOps {
	return sessionOps{
		sessionMembers: osprocess.SessionMembers,
		inSession:      osprocess.Incarnation.InSession,
		incarnationOf:  osprocess.IncarnationOf,
		phase:          osprocess.Incarnation.Phase,
		signalProcess:  procsignal.Signal,
		origin:         osprocess.Incarnation.Origin,
		endLimit:       sessionEndLimit,
	}
}

// sessionEnd ends every program of one command: the members of its session, or
// under a supervisor, which leads the session, every process below it. A member
// can start a program after it was listed and before its signal arrives, so
// listing and killing repeat until a listing made after every known member had
// ended finds no other.
//
// A listing counts only while the session ID stays reserved. An exited leader
// that nobody has reaped reserves it, as does the supervisor itself: held says
// the caller has one. Otherwise a known member that is still in the session after
// the listing has reserved it throughout, since none can return to a session it
// left. That keeper is stopped and killed last. With no member left in the session
// its ID may name another one, so only the known members are killed, by their own
// identity.
//
// No known member left is not yet nobody left: a parent can start a program and
// end between two looks at the process table. So the session is listed once more.
// Whom that finds belongs to the command if a known member started it, and is
// ended like the others. macOS says so, and there a start that is under way goes
// on in a parent that already shows as stopped. Nobody else is signalled, since
// nothing proves that it is the command's, and the end reports it instead of
// success. A supervisor adopts what
// its programs leave, and asks the kernel in place of that listing. Without one a
// gap stays: a program that starts another and ends while that last listing is
// read can hide it.
type sessionEnd struct {
	ops    sessionOps
	leader osprocess.Incarnation
	held   bool
	// known members stay known by incarnation, whatever session they move to.
	known []osprocess.Incarnation
	// origins are the kernel's numbers of what the known members ran, read at each
	// look while they lived, with the member's start: nothing it started is older.
	origins map[uint32]int64
	refused map[osprocess.Incarnation]error
	// asked took a request to exit, killed a SIGKILL.
	asked, killed []osprocess.Incarnation
	// halted is the keeper that was sent SIGSTOP.
	halted osprocess.Incarnation
	// unlisted says why the last listing failed, unproven whom the last listing
	// found without a known member, overdue that the end ran out of time.
	unlisted, unproven, overdue error
}

func (ops sessionOps) newSessionEnd(leader osprocess.Incarnation, held bool, known []osprocess.Incarnation) *sessionEnd {
	e := &sessionEnd{ops: ops, leader: leader, held: held, origins: map[uint32]int64{}, refused: map[osprocess.Incarnation]error{}}
	for _, inc := range known {
		e.learn(inc)
	}
	return e
}

func (e *sessionEnd) learn(inc osprocess.Incarnation) {
	if program, _, ok := e.ops.origin(inc); ok && program != 0 {
		e.origins[program] = inc.Start
	}
	e.known = appendIncarnation(e.known, inc)
}

// startedByKnown reports that the kernel names a known member as the one that
// started inc.
func (e *sessionEnd) startedByKnown(inc osprocess.Incarnation) bool {
	_, startedBy, ok := e.ops.origin(inc)
	if !ok || startedBy == 0 {
		return false
	}
	start, known := e.origins[startedBy]
	return known && inc.Start >= start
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
	if e.held {
		listed := e.list(osprocess.Incarnation{})
		members := e.live()
		e.signalAll(members, syscall.SIGKILL)
		return len(before) == 0 && len(members) == 0 && e.nobodyLeft(listed)
	}
	keeper, kept := e.keeper(before)
	if !kept {
		e.signalAll(before, syscall.SIGKILL)
		return len(before) == 0 && e.vacant()
	}
	// Only a listing that began when the keeper was stopped has every program it
	// started. Stopped by somebody else, such as a debugger, it may be let go.
	stopped := e.halted == keeper && e.ops.phase(keeper) == osprocess.PhaseStopped
	listed := e.list(keeper)
	if !stopped {
		// Nobody else is killed yet: should the keeper go first, another takes over.
		e.halted = keeper
		e.signal(keeper, syscall.SIGSTOP)
		return false
	}
	if !listed {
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
	members := e.live()
	if len(members) > 0 || e.unlisted == nil && e.unproven == nil {
		e.overdue = fmt.Errorf("the programs of session %d did not end in time", e.leader.PID)
	}
	e.signalAll(members, syscall.SIGSTOP)
	if keeper, kept := e.keeper(members); e.held || kept {
		e.list(keeper)
	}
	e.signalAll(e.live(), syscall.SIGKILL)
}

// finishing reports whether a member asked to exit may still be running. Whoever
// was not asked before is asked now, and no member twice: many programs take a
// second request as an order to drop their work.
func (e *sessionEnd) finishing() bool {
	keeper, kept := e.keeper(e.live())
	listed := !e.held && !kept || e.list(keeper)
	members := e.live()
	e.signalAll(slices.DeleteFunc(members, func(inc osprocess.Incarnation) bool { return slices.Contains(e.asked, inc) }), syscall.SIGTERM)
	return !listed || len(e.live()) > 0
}

// vacant reports whether the session is proven to hold nobody once no known
// member can run, and learns whom a known member started. A later process with the
// leader's ID proves it too, since a session's ID is not given away while the
// session has a member. Nobody in such a listing is the command's.
func (e *sessionEnd) vacant() bool {
	e.unproven = nil
	members, err := e.ops.sessionMembers(e.leader.PID)
	e.unlisted = err
	if err != nil {
		return false
	}
	if slices.ContainsFunc(members, func(inc osprocess.Incarnation) bool {
		return inc.PID == e.leader.PID && e.leader.Start > 0 && inc.Start != e.leader.Start
	}) {
		return true
	}
	var strangers []int
	found := false
	for _, inc := range members {
		switch {
		case slices.Contains(e.known, inc) || !e.mayRun(inc):
		case e.startedByKnown(inc):
			e.learn(inc)
			found = true
		default:
			strangers = append(strangers, inc.PID)
		}
	}
	if len(strangers) > 0 {
		e.unproven = fmt.Errorf("session %d still holds processes %v, which are not known to be the command's", e.leader.PID, strangers)
	}
	return len(strangers) == 0 && !found
}

// lookAgain asks once more who may still run and reports what the end left. An
// end that ran out of time is complete if its last kill has reached everyone.
func (e *sessionEnd) lookAgain() error {
	e.overdue = nil
	if len(e.live()) == 0 {
		e.vacant()
	}
	if members := e.live(); len(members) > 0 {
		e.overdue = fmt.Errorf("%d programs of session %d may still run", len(members), e.leader.PID)
	}
	return e.err()
}

// nobodyLeft settles an end that knows no live member. The kernel's own word,
// where it can be had, stands above the process table. A program that refused
// its signal is reported and not waited for.
func (e *sessionEnd) nobodyLeft(listed bool) bool {
	if e.ops.childless == nil {
		return listed
	}
	if e.ops.childless() {
		e.unlisted = nil
		return true
	}
	return listed && len(e.refusing()) > 0
}

func (e *sessionEnd) keeper(members []osprocess.Incarnation) (osprocess.Incarnation, bool) {
	for _, inc := range members {
		if e.ops.inSession(inc, e.leader.PID) {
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
	return e.ops.phase(inc).MayRun()
}

// list adds the session's members if the listing counts, and reports whether it
// does and is complete. Members of an incomplete listing count as well.
func (e *sessionEnd) list(keeper osprocess.Incarnation) bool {
	members, err := e.ops.sessionMembers(e.leader.PID)
	reserved := e.held || e.ops.inSession(keeper, e.leader.PID)
	if reserved {
		for _, inc := range members {
			if !e.held || inc.PID != e.leader.PID {
				e.learn(inc)
			}
		}
	}
	if reserved || err != nil {
		e.unlisted = err
	}
	return err == nil && reserved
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
	if err != nil {
		return
	}
	if sig == syscall.SIGTERM {
		e.asked = appendIncarnation(e.asked, inc)
	} else if sig == syscall.SIGKILL {
		e.killed = appendIncarnation(e.killed, inc)
	}
}

// refusing returns why each program that may still run did not take its signal.
func (e *sessionEnd) refusing() []error {
	var refusals []error
	for _, inc := range e.known {
		if refusal := e.refused[inc]; refusal != nil && e.mayRun(inc) {
			refusals = append(refusals, refusal)
		}
	}
	return refusals
}

// err names what the end left running, or could not look for.
func (e *sessionEnd) err() error {
	cause := errors.Join(append(e.refusing(), e.overdue, e.unlisted, e.unproven)...)
	if cause == nil {
		return nil
	}
	left := &unended{cause: cause}
	for _, inc := range e.known {
		if e.mayRun(inc) {
			left.programs = append(left.programs, inc)
		}
	}
	return left
}

// unended is an incomplete end together with the command's programs that it is
// known to have left. Whom an end only suspects is not among them.
type unended struct {
	cause    error
	programs []osprocess.Incarnation
}

func (u *unended) Error() string { return u.cause.Error() }
func (u *unended) Unwrap() error { return u.cause }

func leftPrograms(err error) []osprocess.Incarnation {
	var left *unended
	if errors.As(err, &left) {
		return left.programs
	}
	return nil
}
