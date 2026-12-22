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

func (ops guardOps) listSessionMembers(sid int) ([]int, osprocess.SessionListingStatus) {
	if ops.sessionMembers != nil {
		return ops.sessionMembers(sid), osprocess.SessionListingComplete
	}
	if ops.sessionMembersChecked != nil {
		return ops.sessionMembersChecked(sid)
	}
	return nil, osprocess.SessionListingFailed
}

func inspectSessionCandidate(
	pid, sid int,
	inspect func(int, int) (osprocess.Incarnation, osprocess.SessionInspection),
	incarnationOf func(int) (osprocess.Incarnation, bool),
	inSession func(osprocess.Incarnation, int) bool,
) (osprocess.Incarnation, osprocess.SessionInspection) {
	if inspect != nil {
		return inspect(pid, sid)
	}
	if incarnationOf == nil {
		return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
	}
	inc, ok := incarnationOf(pid)
	if !ok {
		return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
	}
	if inSession != nil && !inSession(inc, sid) {
		return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
	}
	return inc, osprocess.SessionMemberVerified
}

func signalSessionCandidate(
	inc osprocess.Incarnation,
	sid int,
	sig syscall.Signal,
	signalSessionMember func(osprocess.Incarnation, int, syscall.Signal) error,
	signalProcess func(osprocess.Incarnation, syscall.Signal) error,
	inspect func(int, int) (osprocess.Incarnation, osprocess.SessionInspection),
	inSession func(osprocess.Incarnation, int) bool,
) error {
	if signalSessionMember != nil {
		return signalSessionMember(inc, sid, sig)
	}
	if signalProcess == nil {
		return syscall.ESRCH
	}
	if inspect != nil {
		found, status := inspect(inc.PID, sid)
		if status == osprocess.SessionMemberUncertain {
			return syscall.EAGAIN
		}
		if status != osprocess.SessionMemberVerified || found != inc {
			return syscall.ESRCH
		}
	} else if inSession != nil && !inSession(inc, sid) {
		return syscall.ESRCH
	}
	return signalProcess(inc, sig)
}

func (ops guardOps) inspectCandidate(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
	return inspectSessionCandidate(pid, sid, ops.inspectSessionMember, ops.incarnationOf, ops.incarnationInSession)
}

func (ops guardOps) signalMember(inc osprocess.Incarnation, sid int, sig syscall.Signal) error {
	return signalSessionCandidate(inc, sid, sig, ops.signalSessionMember, ops.signalProcess, ops.inspectSessionMember, ops.incarnationInSession)
}

// discoverBeforeReap snapshots surviving session members while the exited
// leader is still unreaped and reserving session leader.PID. Transient listing
// failures, incomplete listings, and uncertain member inspections are retried
// up to reapedStopMaxPasses while preserving every verified discovery. Returns
// all verified incarnations and whether discovery remained incomplete.
func discoverBeforeReap(leader osprocess.Incarnation, ops guardOps) ([]osprocess.Incarnation, bool) {
	var discovered []osprocess.Incarnation
	for pass := range reapedStopMaxPasses {
		pids, status := ops.listSessionMembers(leader.PID)
		passComplete := status == osprocess.SessionListingComplete
		if status != osprocess.SessionListingFailed {
			for _, pid := range pids {
				if pid <= 0 || pid == leader.PID {
					continue
				}
				inc, inspection := ops.inspectCandidate(pid, leader.PID)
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
		if pass+1 < reapedStopMaxPasses && ops.stopPoll != nil {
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

	if _, ok := aliveWitness(members, ops); ok {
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
					err := ops.signalMember(inc, leader.PID, syscall.SIGSTOP)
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

			witness, alive := aliveWitness(members, ops)
			if !alive {
				break
			}
			discovered, outcome := scanSessionWithOps(leader.PID, witness, ops)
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
				if _, stillAlive := aliveWitness(members, ops); stillAlive {
					continue
				}
			case scanListFailed, scanUncertain:
				hadIncompleteScan = true
				if _, stillAlive := aliveWitness(members, ops); stillAlive {
					continue
				}
				unresolved = true
			}
			break
		}
		if !settled {
			if hadIncompleteScan {
				unresolved = true
			} else if _, alive := aliveWitness(members, ops); alive {
				unresolved = true
			}
		}
	}

	for _, inc := range members {
		err := ops.signalMember(inc, leader.PID, syscall.SIGKILL)
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			unresolved = true
			if stopped[inc] {
				_ = ops.signalMember(inc, leader.PID, syscall.SIGCONT)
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

func aliveWitness(members []osprocess.Incarnation, ops guardOps) (osprocess.Incarnation, bool) {
	for _, inc := range members {
		if ops.incarnationAlive(inc) {
			return inc, true
		}
	}
	return osprocess.Incarnation{}, false
}

func scanSessionWithOps(sid int, witness osprocess.Incarnation, ops guardOps) ([]osprocess.Incarnation, sessionScanOutcome) {
	if !ops.incarnationAlive(witness) {
		return nil, scanWitnessLost
	}
	pids, status := ops.listSessionMembers(sid)
	if status == osprocess.SessionListingFailed {
		return nil, scanListFailed
	}
	var members []osprocess.Incarnation
	uncertain := status == osprocess.SessionListingIncomplete
	for _, pid := range pids {
		if pid <= 0 || pid == sid {
			continue
		}
		inc, inspection := ops.inspectCandidate(pid, sid)
		switch inspection {
		case osprocess.SessionMemberVerified:
			members = appendIncarnation(members, inc)
		case osprocess.SessionMemberAbsentOrReplaced:
		case osprocess.SessionMemberUncertain:
			uncertain = true
		}
	}
	if !ops.incarnationAlive(witness) {
		return nil, scanWitnessLost
	}
	if uncertain {
		return members, scanUncertain
	}
	return members, scanValid
}
