//go:build unix

package exec

import (
	"context"
	"errors"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/workcount"
)

const (
	reapedStopMaxPasses  = 8
	reapedStopWaitBudget = 200 * time.Millisecond
	reapedStopPollStep   = 5 * time.Millisecond
)

// processTable is the host's processes as cleanup sees and signals them.
type processTable struct {
	sessionMembers       func(int) ([]int, osprocess.SessionListingStatus)
	pidAlive             func(int) bool
	incarnationOf        func(int) (osprocess.Incarnation, bool)
	incarnationAlive     func(osprocess.Incarnation) bool
	incarnationState     func(osprocess.Incarnation) osprocess.ProcessState
	inspectSessionMember func(int, int) (osprocess.Incarnation, osprocess.SessionInspection)
	signalProcess        func(osprocess.Incarnation, syscall.Signal) error
	signalSessionMember  func(osprocess.Incarnation, int, syscall.Signal) error
	signalGroup          func(osprocess.Incarnation, syscall.Signal) error
	signalSupervisor     func(osprocess.Incarnation, bool) error
	stopPoll             func(time.Duration)
	now                  func() time.Time
}

func hostProcessTable() processTable {
	return processTable{
		sessionMembers:       osprocess.SessionMembers,
		pidAlive:             osprocess.Alive,
		incarnationOf:        osprocess.IncarnationOf,
		incarnationAlive:     osprocess.Incarnation.Alive,
		incarnationState:     osprocess.StateOf,
		inspectSessionMember: osprocess.InspectSessionMember,
		signalProcess:        osprocess.Signal,
		signalSessionMember:  osprocess.SignalSessionMember,
		signalGroup:          osprocess.SignalGroup,
		signalSupervisor:     signalSupervisor,
		stopPoll:             time.Sleep,
		now:                  time.Now,
	}
}

// stopRecord is what a cleanup knows about the processes it had to end. The
// guard and the companion let go of a command's files and tracking only when
// its record is finished.
type stopRecord struct {
	known []osprocess.Incarnation
	// unaccounted is set when a listing was incomplete or a signal failed, so a
	// process outside known may still run.
	unaccounted bool
}

// signalled records inc and the result of the signal that should end it.
func (r *stopRecord) signalled(inc osprocess.Incarnation, delivered bool) {
	r.known = appendIncarnation(r.known, inc)
	r.unaccounted = r.unaccounted || !delivered
}

func (r *stopRecord) join(other stopRecord) {
	for _, inc := range other.known {
		r.known = appendIncarnation(r.known, inc)
	}
	r.unaccounted = r.unaccounted || other.unaccounted
}

// finished reports whether everything was listed and signalled, and every known
// process is seen to have ended within the bound.
func (r *stopRecord) finished(table processTable, within time.Duration) bool {
	if r.unaccounted {
		return false
	}
	deadline := table.now().Add(within)
	for !table.allEnded(r.known) {
		if !table.now().Before(deadline) {
			return false
		}
		workcount.Polled(context.Background(), "exec.stopRecord.finished")
		table.stopPoll(reapedStopPollStep)
	}
	return true
}

// allEnded needs evidence for each process; one that cannot be read has not ended.
func (t processTable) allEnded(processes []osprocess.Incarnation) bool {
	return len(t.withoutEnded(processes)) == 0
}

func (t processTable) withoutEnded(processes []osprocess.Incarnation) []osprocess.Incarnation {
	var kept []osprocess.Incarnation
	for _, inc := range processes {
		if t.incarnationState(inc) != osprocess.StateExited {
			kept = append(kept, inc)
		}
	}
	return kept
}

// undelivered reports whether err leaves the process without its signal. One
// that ended or left the session needs none; whether it ended is asked apart.
func undelivered(err error) bool {
	return err != nil && !errors.Is(err, syscall.ESRCH)
}

// stopSession ends the known members of session sid and every other member it
// finds. It first freezes them, so no fork escapes the listing. A member that
// cannot be killed is resumed rather than left stopped.
func stopSession(sid int, known []osprocess.Incarnation, table processTable) stopRecord {
	members, stopped, complete := freezeSession(sid, known, table)
	record := stopRecord{unaccounted: !complete}
	for _, inc := range members {
		if inc.PID == sid {
			// The group signal also reaches members no listing could identify.
			_ = table.signalGroup(inc, syscall.SIGKILL)
		}
		failed := undelivered(table.signalSessionMember(inc, sid, syscall.SIGKILL))
		if failed && stopped[inc] {
			_ = table.signalSessionMember(inc, sid, syscall.SIGCONT)
		}
		record.signalled(inc, !failed)
	}
	return record
}

// freezeSession stops members and lists the session until a listing finds
// nothing new while all of them are stopped. It reports whether it got there, or
// the session ran empty after listings that missed nothing.
func freezeSession(sid int, known []osprocess.Incarnation, table processTable) (members []osprocess.Incarnation, stopped map[osprocess.Incarnation]bool, complete bool) {
	members = append(members, known...)
	stopped = make(map[osprocess.Incarnation]bool, len(members))
	deadline := table.now().Add(reapedStopWaitBudget)
	missed := false
	for range reapedStopMaxPasses {
		quiet := true
		for _, inc := range members {
			if !stopMember(inc, sid, stopped, deadline, table) {
				quiet = false
			}
		}
		witness, standing := sessionWitness(sid, members, table)
		if standing == osprocess.SessionMemberAbsentOrReplaced {
			return members, stopped, !missed
		}
		outcome := scanUncertain
		var found []osprocess.Incarnation
		if standing == osprocess.SessionMemberVerified {
			found, outcome = scanSession(sid, witness, table)
		}
		var fresh []osprocess.Incarnation
		for _, inc := range found {
			if !hasIncarnation(members, inc) {
				members = append(members, inc)
				fresh = append(fresh, inc)
			}
		}
		trackReaperMembers(sid, fresh)
		switch outcome {
		case scanValid:
			if len(fresh) > 0 {
				continue
			}
			if quiet {
				return members, stopped, true
			}
		case scanWitnessLost:
			continue
		case scanListFailed, scanUncertain:
			missed = true
		}
		table.stopPoll(reapedStopPollStep)
	}
	return members, stopped, false
}

// stopMember reports whether inc can no longer fork into the session.
func stopMember(inc osprocess.Incarnation, sid int, stopped map[osprocess.Incarnation]bool, deadline time.Time, table processTable) bool {
	switch table.incarnationState(inc) {
	case osprocess.StateExited, osprocess.StateStopped:
		return true
	case osprocess.StateRunning, osprocess.StateUnknown:
	}
	if !stopped[inc] {
		if err := table.signalSessionMember(inc, sid, syscall.SIGSTOP); err != nil {
			return !undelivered(err)
		}
		stopped[inc] = true
	}
	return awaitStoppedOrExited(inc, deadline, table)
}

func awaitStoppedOrExited(inc osprocess.Incarnation, deadline time.Time, table processTable) bool {
	for {
		switch table.incarnationState(inc) {
		case osprocess.StateStopped, osprocess.StateExited:
			return true
		case osprocess.StateRunning, osprocess.StateUnknown:
		}
		remaining := deadline.Sub(table.now())
		if remaining <= 0 {
			return false
		}
		table.stopPoll(min(reapedStopPollStep, remaining))
	}
}

// sessionWitness finds a known process that reserves session sid. Without one it
// reports whether some process could not be read or none is left in the session.
func sessionWitness(sid int, known []osprocess.Incarnation, table processTable) (osprocess.Incarnation, osprocess.SessionInspection) {
	standing := osprocess.SessionMemberAbsentOrReplaced
	for _, inc := range known {
		switch reservesSession(inc, sid, table) {
		case osprocess.SessionMemberVerified:
			return inc, osprocess.SessionMemberVerified
		case osprocess.SessionMemberUncertain:
			standing = osprocess.SessionMemberUncertain
		case osprocess.SessionMemberAbsentOrReplaced:
		}
	}
	return osprocess.Incarnation{}, standing
}

// reservesSession verifies that inc keeps the number sid from being used again.
// The leader cannot leave its session and holds the number until it is reaped;
// any other process holds it only as a member.
func reservesSession(inc osprocess.Incarnation, sid int, table processTable) osprocess.SessionInspection {
	if inc.PID == sid {
		switch {
		case table.incarnationAlive(inc):
			return osprocess.SessionMemberVerified
		case table.incarnationState(inc) == osprocess.StateExited:
			return osprocess.SessionMemberAbsentOrReplaced
		default:
			return osprocess.SessionMemberUncertain
		}
	}
	found, inspection := table.inspectSessionMember(inc.PID, sid)
	if inspection == osprocess.SessionMemberVerified && found != inc {
		return osprocess.SessionMemberAbsentOrReplaced
	}
	return inspection
}

type sessionScanOutcome uint8

const (
	scanValid sessionScanOutcome = iota
	scanWitnessLost
	scanListFailed
	scanUncertain
)

// scanSession lists the members of session sid. The listing counts only when
// witness reserves the number before and after it.
func scanSession(sid int, witness osprocess.Incarnation, table processTable) ([]osprocess.Incarnation, sessionScanOutcome) {
	if outcome := witnessOutcome(witness, sid, table); outcome != scanValid {
		return nil, outcome
	}
	pids, status := table.sessionMembers(sid)
	if status == osprocess.SessionListingFailed {
		return nil, scanListFailed
	}
	var members []osprocess.Incarnation
	uncertain := status == osprocess.SessionListingIncomplete
	for _, pid := range pids {
		if pid <= 0 || pid == sid {
			continue
		}
		inc, inspection := table.inspectSessionMember(pid, sid)
		switch inspection {
		case osprocess.SessionMemberVerified:
			members = appendIncarnation(members, inc)
		case osprocess.SessionMemberAbsentOrReplaced:
		case osprocess.SessionMemberUncertain:
			uncertain = true
		}
	}
	if outcome := witnessOutcome(witness, sid, table); outcome != scanValid {
		return nil, outcome
	}
	if uncertain {
		return members, scanUncertain
	}
	return members, scanValid
}

func witnessOutcome(witness osprocess.Incarnation, sid int, table processTable) sessionScanOutcome {
	switch reservesSession(witness, sid, table) {
	case osprocess.SessionMemberVerified:
		return scanValid
	case osprocess.SessionMemberUncertain:
		return scanUncertain
	case osprocess.SessionMemberAbsentOrReplaced:
	}
	return scanWitnessLost
}
