//go:build unix

package exec

import (
	"errors"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
)

const (
	reapedStopMaxPasses  = 8
	reapedStopWaitBudget = 200 * time.Millisecond
	reapedStopPollStep   = 5 * time.Millisecond
)

type sessionScanOutcome uint8

const (
	scanValid sessionScanOutcome = iota
	scanWitnessLost
	scanListFailed
	scanUncertain
)

// discoverBeforeReap snapshots surviving session members while the exited
// leader is still unreaped and reserving session leader.PID. Transient listing
// failures, incomplete listings, and uncertain member inspections are retried
// up to reapedStopMaxPasses while preserving every verified discovery. Returns
// all verified incarnations and whether discovery remained incomplete.
func discoverBeforeReap(leader osprocess.Incarnation, ops guardOps) ([]osprocess.Incarnation, bool) {
	var discovered []osprocess.Incarnation
	for pass := range reapedStopMaxPasses {
		pids, status := ops.sessionMembers(leader.PID)
		passComplete := status == osprocess.SessionListingComplete
		if status != osprocess.SessionListingFailed {
			for _, pid := range pids {
				if pid <= 0 || pid == leader.PID {
					continue
				}
				inc, inspection := ops.inspectSessionMember(pid, leader.PID)
				switch inspection {
				case osprocess.SessionMemberVerified:
					discovered = appendIncarnation(discovered, inc)
				case osprocess.SessionMemberAbsentOrReplaced:
				case osprocess.SessionMemberUncertain:
					passComplete = false
				}
			}
		}
		if passComplete {
			return discovered, false
		}
		if pass+1 < reapedStopMaxPasses {
			ops.stopPoll(reapedStopPollStep)
		}
	}
	return discovered, true
}

// admitReapedSweepLocked installs the in-flight sweep channel and snapshots
// inputs while holding unixGuard.mu so concurrent kill() and release() callers
// observe admission atomically with timers.released.
func (g *unixGuard) admitReapedSweepLocked() (chan struct{}, osprocess.Incarnation, []osprocess.Incarnation, guardOps) {
	done := make(chan struct{})
	g.sweeping = done
	leader := g.leader
	members := append([]osprocess.Incarnation(nil), g.snapshot...)
	ops := g.ops
	return done, leader, members, ops
}

// finishReapedSweep executes an admitted post-reap sweep outside unixGuard.mu
// and publishes its discovered members and unresolved state before unblocking
// waiters.
func (g *unixGuard) finishReapedSweep(done chan struct{}, leader osprocess.Incarnation, members []osprocess.Incarnation, ops guardOps) {
	updated, unresolved := sweepReapedSession(leader, members, ops)

	g.mu.Lock()
	for _, inc := range updated {
		g.snapshot = appendIncarnation(g.snapshot, inc)
	}
	g.unresolved = g.unresolved || unresolved
	g.reapedSwept = true
	g.sweeping = nil
	close(done)
	g.mu.Unlock()
}

// sweepReapedSession freezes known surviving members of a reaped session with
// SIGSTOP, waits for each member to be observed stopped or exited before
// treating a session scan as conclusive, retries on mid-scan witness loss while
// another member still reserves the session, and then delivers SIGKILL to the
// full set. Runs without holding unixGuard.mu.
//
// Returns the full set of discovered incarnations and whether unresolved work
// remains (delivery errors, stop-observation timeout, listing failure, or pass
// exhaustion). If SIGKILL fails on a member we stopped, SIGCONT is sent to that
// verified incarnation so it is never silently stranded in SIGSTOP.
func sweepReapedSession(leader osprocess.Incarnation, members []osprocess.Incarnation, ops guardOps) ([]osprocess.Incarnation, bool) {
	if len(members) == 0 {
		return members, false
	}
	unresolved := false
	stopped := make(map[osprocess.Incarnation]bool, len(members))

	if _, ok := aliveWitness(members, ops.incarnationAlive); ok {
		deadline := ops.now().Add(reapedStopWaitBudget)
		settled := false
		hadIncompleteScan := false
		for range reapedStopMaxPasses {
			allQuiesced := true
			for _, inc := range members {
				state := ops.incarnationState(inc)
				if state == osprocess.StateExited || state == osprocess.StateStopped {
					continue
				}
				if !stopped[inc] {
					err := ops.signalProcess(inc, syscall.SIGSTOP)
					if err != nil && !errors.Is(err, syscall.ESRCH) {
						unresolved = true
						allQuiesced = false
						continue
					}
					if err == nil {
						stopped[inc] = true
					}
				}
				if !awaitStoppedOrExited(inc, deadline, ops) {
					unresolved = true
					allQuiesced = false
				}
			}

			witness, alive := ops.sessionWitness(leader.PID, members)
			if !alive {
				if _, moved := aliveWitness(members, ops.incarnationAlive); moved {
					settled = allQuiesced && sessionEnded(leader, ops.processTable)
				}
				break
			}
			discovered, outcome := scanSession(leader.PID, witness, ops.processTable)
			var fresh []osprocess.Incarnation
			for _, inc := range discovered {
				if !hasIncarnation(members, inc) {
					members = append(members, inc)
					fresh = append(fresh, inc)
				}
			}
			if len(fresh) > 0 {
				trackReaperMembers(leader.PID, fresh)
			}
			switch outcome {
			case scanValid:
				if len(fresh) > 0 {
					continue
				}
				if allQuiesced {
					settled = true
				}
			case scanWitnessLost:
				if _, stillAlive := aliveWitness(members, ops.incarnationAlive); stillAlive {
					continue
				}
			case scanListFailed, scanUncertain:
				hadIncompleteScan = true
				if _, stillAlive := aliveWitness(members, ops.incarnationAlive); stillAlive {
					continue
				}
				unresolved = true
			}
			break
		}
		if !settled {
			if hadIncompleteScan {
				unresolved = true
			} else if _, alive := aliveWitness(members, ops.incarnationAlive); alive {
				unresolved = true
			}
		}
	}

	for _, inc := range members {
		err := ops.signalProcess(inc, syscall.SIGKILL)
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			unresolved = true
			if stopped[inc] {
				_ = ops.signalProcess(inc, syscall.SIGCONT)
			}
		}
	}
	return members, unresolved
}

func awaitStoppedOrExited(inc osprocess.Incarnation, deadline time.Time, ops guardOps) bool {
	for {
		switch ops.incarnationState(inc) {
		case osprocess.StateStopped, osprocess.StateExited:
			return true
		case osprocess.StateRunning, osprocess.StateUnknown:
		}
		remaining := deadline.Sub(ops.now())
		if remaining <= 0 {
			return false
		}
		step := min(reapedStopPollStep, remaining)
		ops.stopPoll(step)
	}
}

func aliveWitness(members []osprocess.Incarnation, alive func(osprocess.Incarnation) bool) (osprocess.Incarnation, bool) {
	for _, inc := range members {
		if alive(inc) {
			return inc, true
		}
	}
	return osprocess.Incarnation{}, false
}

// A known process can change sessions. It still needs to end, but it no
// longer prevents another session from taking the old number.
func (table processTable) inSession(sid int, inc osprocess.Incarnation) bool {
	if inc.PID == sid {
		return table.incarnationAlive(inc)
	}
	current, status := table.inspectSessionMember(inc.PID, sid)
	return status == osprocess.SessionMemberVerified && current == inc
}

func (table processTable) sessionWitness(sid int, known []osprocess.Incarnation) (osprocess.Incarnation, bool) {
	for _, inc := range known {
		if table.inSession(sid, inc) {
			return inc, true
		}
	}
	return osprocess.Incarnation{}, false
}

// scanSession binds the members of session sid while witness keeps its ID reserved.
func scanSession(sid int, witness osprocess.Incarnation, table processTable) ([]osprocess.Incarnation, sessionScanOutcome) {
	if !table.inSession(sid, witness) {
		return nil, scanWitnessLost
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
	if !table.inSession(sid, witness) {
		return nil, scanWitnessLost
	}
	if uncertain {
		return members, scanUncertain
	}
	return members, scanValid
}
