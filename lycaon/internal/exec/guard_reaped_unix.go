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
)

func (ops guardOps) listSessionMembers(sid int) ([]int, bool) {
	if ops.sessionMembers != nil {
		return ops.sessionMembers(sid), true
	}
	if ops.sessionMembersChecked != nil {
		return ops.sessionMembersChecked(sid)
	}
	return nil, false
}

// runReapedSweep serializes post-reap kill sweeps across concurrent kill() and
// release() callers without holding unixGuard.mu during waits.
func (g *unixGuard) runReapedSweep() {
	for {
		g.mu.Lock()
		if ch := g.sweeping; ch != nil {
			g.mu.Unlock()
			<-ch
			continue
		}
		if !g.reaped || g.leader.PID <= 0 || g.supervised {
			g.mu.Unlock()
			return
		}
		done := make(chan struct{})
		g.sweeping = done
		leader := g.leader
		members := append([]osprocess.Incarnation(nil), g.snapshot...)
		ops := g.ops
		g.mu.Unlock()

		updated, unresolved := sweepReapedSession(leader, members, ops)

		g.mu.Lock()
		for _, inc := range updated {
			g.snapshot = appendIncarnation(g.snapshot, inc)
		}
		g.unresolved = g.unresolved || unresolved
		g.sweeping = nil
		close(done)
		g.mu.Unlock()
		return
	}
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

			witness, alive := aliveWitness(members, ops)
			if !alive {
				break
			}
			discovered, outcome := scanSessionWithOps(leader.PID, witness, ops)
			if outcome != scanValid {
				if outcome == scanListFailed {
					unresolved = true
				}
				if _, stillAlive := aliveWitness(members, ops); stillAlive {
					continue
				}
				break
			}
			var fresh []osprocess.Incarnation
			for _, inc := range discovered {
				if !hasIncarnation(members, inc) {
					members = append(members, inc)
					fresh = append(fresh, inc)
				}
			}
			if len(fresh) > 0 {
				trackReaperMembers(leader.PID, fresh)
				continue
			}
			if allQuiesced {
				settled = true
			}
			break
		}
		if !settled {
			if _, alive := aliveWitness(members, ops); alive {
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
	pids, ok := ops.listSessionMembers(sid)
	if !ok {
		return nil, scanListFailed
	}
	var members []osprocess.Incarnation
	for _, pid := range pids {
		if pid <= 0 || pid == sid {
			continue
		}
		inc, ok := ops.incarnationOf(pid)
		if !ok {
			continue
		}
		if ops.incarnationInSession != nil && !ops.incarnationInSession(inc, sid) {
			continue
		}
		members = appendIncarnation(members, inc)
	}
	if !ops.incarnationAlive(witness) {
		return nil, scanWitnessLost
	}
	return members, scanValid
}
