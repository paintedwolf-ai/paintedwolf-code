//go:build unix

package exec

import "github.com/lycaon/lycaon/internal/osprocess"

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
	record := stopSession(leader.PID, members, ops.processTable)
	unresolved := !record.finished(ops.processTable, reapedStopWaitBudget)

	g.mu.Lock()
	for _, inc := range record.known {
		g.snapshot = appendIncarnation(g.snapshot, inc)
	}
	g.unresolved = g.unresolved || unresolved
	g.reapedSwept = true
	g.sweeping = nil
	close(done)
	g.mu.Unlock()
}
