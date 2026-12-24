//go:build unix

package exec

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/workcount"
)

// sessionEndLimit bounds the end of a session with a member the kernel cannot
// end yet, such as one blocked in a device.
const sessionEndLimit = 2 * time.Second

type sessionOps struct {
	sessionMembers   func(int) []int
	incarnationOf    func(int) (osprocess.Incarnation, bool)
	incarnationAlive func(osprocess.Incarnation) bool
	phase            func(osprocess.Incarnation) osprocess.Phase
	signalProcess    func(osprocess.Incarnation, syscall.Signal) error
}

func defaultSessionOps() sessionOps {
	return sessionOps{
		sessionMembers:   osprocess.SessionMembers,
		incarnationOf:    osprocess.IncarnationOf,
		incarnationAlive: osprocess.Incarnation.Alive,
		phase:            osprocess.Incarnation.Phase,
		signalProcess:    osprocess.Signal,
	}
}

// end kills every member of session sid and returns those it killed. A member can
// start a program after it was listed and before its signal arrives, so listing
// and killing repeat until a listing made after every known member had ended finds
// no other.
//
// A listing proves membership only while the session ID stays reserved. An
// exited leader that nobody has reaped reserves it: held says the caller has one.
// Otherwise one known member is stopped and killed last, so it starts nothing and
// the ID cannot pass to another session in between.
func (ops sessionOps) end(sid int, held bool, known []osprocess.Incarnation) []osprocess.Incarnation {
	e := &sessionEnd{ops: ops, sid: sid, held: held, known: slices.Clone(known), refused: map[osprocess.Incarnation]bool{}}
	deadline := time.Now().Add(sessionEndLimit)
	for !e.step() {
		if time.Now().After(deadline) {
			members := e.live()
			slog.Warn("a stopped command's session did not end", "session", sid, "members", len(members))
			e.kill(members)
			break
		}
		workcount.Polled(context.Background(), "exec.endSession")
		time.Sleep(5 * time.Millisecond)
	}
	return e.killed
}

type sessionEnd struct {
	ops  sessionOps
	sid  int
	held bool
	// known members stay known by incarnation, whatever session they move to.
	known   []osprocess.Incarnation
	refused map[osprocess.Incarnation]bool
	killed  []osprocess.Incarnation
}

// step lists and signals once, and reports whether the session has ended.
func (e *sessionEnd) step() bool {
	before := e.live()
	if e.held {
		e.list()
		members := e.live()
		e.kill(members)
		return len(before) == 0 && len(members) == 0
	}
	if len(before) == 0 {
		return true
	}
	keeper := before[0]
	stopped := e.ops.phase(keeper) == osprocess.PhaseStopped
	e.list(keeper)
	if !stopped {
		// Nobody else is killed yet: should the keeper exit first, another takes over.
		e.signal(keeper, syscall.SIGSTOP)
		return false
	}
	others := slices.DeleteFunc(e.live(), func(inc osprocess.Incarnation) bool { return inc == keeper })
	if len(before) == 1 && len(others) == 0 {
		e.signal(keeper, syscall.SIGKILL)
		return true
	}
	e.kill(others)
	return false
}

// live returns the known members that can still run and accept our signals.
func (e *sessionEnd) live() []osprocess.Incarnation {
	var members []osprocess.Incarnation
	for _, inc := range e.known {
		if phase := e.ops.phase(inc); !e.refused[inc] && (phase == osprocess.PhaseRunning || phase == osprocess.PhaseStopped) {
			members = append(members, inc)
		}
	}
	return members
}

// list adds the session's members, unless a keeper that reserved the session ID
// was gone by the end of the listing.
func (e *sessionEnd) list(keepers ...osprocess.Incarnation) {
	var members []osprocess.Incarnation
	for _, pid := range e.ops.sessionMembers(e.sid) {
		if pid <= 0 || pid == e.sid {
			continue
		}
		if inc, ok := e.ops.incarnationOf(pid); ok {
			members = append(members, inc)
		}
	}
	for _, keeper := range keepers {
		if !e.ops.incarnationAlive(keeper) {
			return
		}
	}
	for _, inc := range members {
		e.known = appendIncarnation(e.known, inc)
	}
}

func (e *sessionEnd) kill(members []osprocess.Incarnation) {
	for _, inc := range members {
		e.signal(inc, syscall.SIGKILL)
	}
}

func (e *sessionEnd) signal(inc osprocess.Incarnation, sig syscall.Signal) {
	err := e.ops.signalProcess(inc, sig)
	if errors.Is(err, syscall.EPERM) {
		e.refused[inc] = true
	}
	if err == nil && sig == syscall.SIGKILL {
		e.killed = appendIncarnation(e.killed, inc)
	}
}
