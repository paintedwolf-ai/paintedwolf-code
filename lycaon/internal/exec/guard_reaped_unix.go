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

// sweepReapedSession freezes known surviving members of a reaped session with
// SIGSTOP, waits for each member to be observed stopped or exited before
// treating a session scan as conclusive, repeats until no fresh members appear,
// and then delivers SIGKILL to the full set. Runs without holding unixGuard.mu.
//
// Returns the full set of discovered incarnations and whether unresolved work
// remains (delivery errors, stop-observation timeout, or pass exhaustion).
// If SIGKILL fails on a member we stopped, SIGCONT is sent to that verified
// incarnation so it is never silently stranded in SIGSTOP.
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
			var fresh []osprocess.Incarnation
			for _, inc := range scanSessionWithOps(leader.PID, witness, ops) {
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

func scanSessionWithOps(sid int, witness osprocess.Incarnation, ops guardOps) []osprocess.Incarnation {
	if !ops.incarnationAlive(witness) {
		return nil
	}
	var members []osprocess.Incarnation
	for _, pid := range ops.sessionMembers(sid) {
		if pid <= 0 || pid == sid {
			continue
		}
		if inc, ok := ops.incarnationOf(pid); ok {
			members = appendIncarnation(members, inc)
		}
	}
	if !ops.incarnationAlive(witness) {
		return nil
	}
	return members
}
