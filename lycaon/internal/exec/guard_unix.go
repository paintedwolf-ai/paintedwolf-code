//go:build unix

package exec

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/sandboxmark"
	"github.com/lycaon/lycaon/internal/workcount"
)

// DefaultBelowNormalNice is the nice value applied for ProcessPriorityBelowNormal.
const DefaultBelowNormalNice = 5

// supervisorLaunchGrace bounds how long a held termination waits for the
// supervisor's launch report. It covers a slow re-exec on a loaded host, and it
// keeps a supervisor that never reports from blocking a caller without a WaitDelay.
const supervisorLaunchGrace = 10 * time.Second

type guardOps struct {
	sessionOps
	signalGroup      func(osprocess.Incarnation, syscall.Signal) error
	signalSupervisor func(osprocess.Incarnation, bool) bool
	// awaitExit reports whether it observed the leader's exit.
	awaitExit func(int) bool
	// exited reports, without blocking, whether the leader has exited.
	exited func(int) bool
	// afterFunc schedules a callback after d and returns its stop function.
	afterFunc func(time.Duration, func()) func() bool
}

// platformOps are the process operations of every end: the guard's, the
// supervisor's and the companion's. Tests let single operations fail.
var platformOps = defaultGuardOps

func defaultGuardOps() guardOps {
	return guardOps{
		sessionOps:  defaultSessionOps(),
		signalGroup: procsignal.SignalGroup,
		signalSupervisor: func(inc osprocess.Incarnation, hard bool) bool {
			return signalSupervisor(inc.PID, inc.Start, hard)
		},
		awaitExit: osprocess.AwaitExit,
		exited:    osprocess.Exited,
		afterFunc: func(d time.Duration, fn func()) func() bool {
			timer := time.AfterFunc(d, fn)
			return timer.Stop
		},
	}
}

type guardTimers struct {
	launchGrace time.Duration
	launch      func() bool
	kill        func() bool
	released    bool
}

type signalDelivery struct {
	any    bool
	leader bool
}

type unixGuard struct {
	belowNormal bool
	supervised  bool
	mark        sandboxmark.Launch
	leader      osprocess.Incarnation
	// untrack releases the group from the reaper that kills it if the engine dies.
	untrack func()
	ops     guardOps

	mu sync.Mutex
	// reaped is set under mu once the leader's exit is observed: before cmd.Wait
	// collects it when awaitExit saw the exit, otherwise after cmd.Wait returns.
	// Until then the leader may be running and is signalled directly.
	reaped bool
	// leaderTermDelivered records that the leader itself accepted SIGTERM so
	// confirmEnding preserves TerminateGrace while awaiting exit or escalation.
	leaderTermDelivered bool
	// leaderKillDelivered records that the leader itself accepted hard
	// escalation (SIGKILL, or SIGUSR2 for a supervisor).
	leaderKillDelivered bool
	// killAttempted records that hard escalation has already run at least once.
	killAttempted bool
	// stateChanged is closed under mu whenever exit or escalation state advances.
	stateChanged chan struct{}
	settledCount int
	// record names a process to whoever settles its folder later.
	record func(osprocess.Incarnation) error
	// supervisorEnd reads what a supervisor's own end left running.
	supervisorEnd func() error
	// end is the session's one end. Programs that outlived its whole time limit do
	// not get another one; release only looks at them again.
	end *sessionEnd
	// ended is closed when end has run. Until then its fields belong to it alone.
	ended chan struct{}
	// sessionLeft is what the end of the session left running, launchLeft what the
	// supervisor or the sandbox's own end did.
	sessionLeft, launchLeft error
	snapshot                []osprocess.Incarnation
	// asked are the members that a request to exit has reached.
	asked []osprocess.Incarnation
	// snapshotErr says why the last listing of the session is missing.
	snapshotErr error
	served      int
	// terminated marks a tree that was asked to exit, by a stop or because its
	// command has ended; release then sweeps whatever outlived the leader.
	terminated bool
	// awaitingLaunch holds termination until a supervised command reports its
	// launch: before the supervisor installs its handlers a signal kills it,
	// and the parent would see a failed start instead of a terminated command.
	awaitingLaunch bool
	// heldTerminate is a termination requested while awaitingLaunch.
	heldTerminate bool
	timers        guardTimers
}

func newRunGuard(priority ProcessPriority) (runGuard, error) {
	return &unixGuard{
		belowNormal: priority == ProcessPriorityBelowNormal,
		ops:         platformOps(),
		timers:      guardTimers{launchGrace: supervisorLaunchGrace},
	}, nil
}

func (g *unixGuard) configure(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	// A new session is its own group with no controlling terminal; a bare group
	// under a terminal is a background job that stops on its first terminal read.
	// A session leader cannot also Setpgid.
	cmd.SysProcAttr.Setsid = true
	cmd.SysProcAttr.Setpgid = false
	g.awaitingLaunch = commandSupervisor(cmd)
	// Cancellation terminates the entire session the leader started.
	cmd.Cancel = func() error {
		g.terminate(cmd)
		return nil
	}
}

func (g *unixGuard) onStarted(cmd *exec.Cmd, record func(osprocess.Incarnation) error) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	countLaunch(cmd)
	g.mu.Lock()
	g.record = record
	g.mark = launchMark(cmd)
	g.supervised = commandSupervisor(cmd)
	g.recordSessionLocked(cmd)
	g.mu.Unlock()
	if err := g.confirmLaunch(cmd); err != nil {
		return err
	}
	if g.belowNormal {
		if err := osprocess.RaiseNice(cmd.Process.Pid, DefaultBelowNormalNice); err != nil {
			return err
		}
	}
	return recordStarted(cmd, record)
}

// recordSessionLocked stores the session leader's incarnation. A leader that has
// already exited still names its session until it is reaped.
func (g *unixGuard) recordSessionLocked(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		return
	}
	inc, ok := g.ops.incarnationOf(cmd.Process.Pid)
	if !ok {
		return
	}
	g.leader = inc
	if g.supervised {
		g.untrack = trackIncarnation(reaperSupervisor, inc)
	} else {
		g.untrack = trackIncarnation(reaperGroup, inc)
	}
}

// identifyLocked looks for the leader's start time again while only its ID is
// known. Until the leader is reaped, no other process has that ID.
func (g *unixGuard) identifyLocked(cmd *exec.Cmd) {
	if g.leader.Start <= 0 && !g.reaped && cmd != nil && cmd.Process != nil {
		g.recordSessionLocked(cmd)
	}
}

// confirmLaunch reads the supervisor's launch report, then delivers a
// termination requested while the launch was unconfirmed.
func (g *unixGuard) confirmLaunch(cmd *exec.Cmd) error {
	served, end, err := supervisorLaunch(cmd)
	g.mu.Lock()
	g.served, g.supervisorEnd = served, end
	held := g.heldTerminate && err == nil
	g.awaitingLaunch, g.heldTerminate = false, false
	if g.timers.launch != nil {
		g.timers.launch()
		g.timers.launch = nil
	}
	if held {
		g.deliverTerminateLocked(cmd)
	}
	g.notifyStateLocked()
	g.mu.Unlock()
	return err
}

func (g *unixGuard) wait(cmd *exec.Cmd) error {
	if cmd == nil {
		return nil
	}
	exited := cmd.Process != nil && g.ops.awaitExit(cmd.Process.Pid)
	g.mu.Lock()
	g.snapshotMembersLocked(cmd)
	if exited {
		g.askRestLocked(cmd)
	}
	if exited && g.terminated && !g.supervised && g.leader.PID > 0 {
		g.finishSessionLocked(true)
	}
	if exited && !g.reaped {
		g.reaped = true
		g.notifyStateLocked()
	}
	g.mu.Unlock()
	ended, stopErr, waitErr := waitWithLaunchMark(cmd, g.mark)
	g.mu.Lock()
	supervisorEnd := g.supervisorEnd
	g.mu.Unlock()
	if supervisorEnd != nil {
		stopErr = errors.Join(stopErr, supervisorEnd())
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reaped = true
	g.settledCount = ended
	g.launchLeft = stopErr
	if !exited {
		g.lookAfterReapLocked()
		g.askRestLocked(cmd) // release waits for them and ends them
	}
	g.notifyStateLocked()
	return waitErr
}

// lookAfterReapLocked lists the session of a command whose exit nobody observed: it
// may have started a program after the listing before that.
func (g *unixGuard) lookAfterReapLocked() {
	if g.supervised || g.leader.PID <= 0 || g.end != nil || g.mark != (sandboxmark.Launch{}) {
		return
	}
	if err := g.ops.newSessionEnd(g.leader, false, g.snapshot).lookAgain(); err != nil {
		g.snapshotErr = errors.Join(g.snapshotErr, err)
	}
}

// askRestLocked asks the programs that a command left to exit, once the command
// has ended by itself. They have the time that a stop gives, as under a supervisor.
func (g *unixGuard) askRestLocked(cmd *exec.Cmd) {
	if g.terminated || g.supervised || g.leader.PID <= 0 || g.mark != (sandboxmark.Launch{}) {
		return // the end of a sandboxed launch is found by its mark
	}
	if len(g.snapshot) == 0 && g.snapshotErr == nil {
		return
	}
	g.terminated = true
	g.signalMembersLocked(syscall.SIGTERM)
	g.timers.kill = g.ops.afterFunc(TerminateGrace, func() { g.kill(cmd) })
}

// finishSessionLocked gives a terminated session whose leader has exited the
// rest of its grace, then ends what remains. The kill that closes the grace needs
// g.mu, so waiting releases it.
func (g *unixGuard) finishSessionLocked(held bool) {
	if g.end != nil {
		g.endSessionLocked(held)
		return
	}
	grace := g.ops.newSessionEnd(g.leader, held, g.snapshot)
	grace.asked = g.asked
	for g.timers.kill != nil && !g.killAttempted && grace.finishing() {
		g.mu.Unlock()
		workcount.Polled(context.Background(), "exec.finishSession")
		time.Sleep(sessionEndPoll)
		g.mu.Lock()
	}
	for _, inc := range grace.known {
		g.snapshot = appendIncarnation(g.snapshot, inc)
	}
	g.endSessionLocked(held)
}

// endSessionLocked kills the rest of the session and reports whether it killed
// any. The end runs without g.mu: it can take its whole limit, and a caller that
// stops several commands must get on to the next. A second call waits for it.
func (g *unixGuard) endSessionLocked(held bool) bool {
	if g.end != nil {
		g.mu.Unlock()
		<-g.ended
		g.mu.Lock()
		return false
	}
	g.end = g.ops.newSessionEnd(g.leader, held, g.snapshot)
	g.end.unlisted = g.snapshotErr
	g.ended = make(chan struct{})
	g.mu.Unlock()
	left := g.end.run()
	g.mu.Lock()
	g.sessionLeft = left
	g.snapshot, g.snapshotErr = g.end.known, g.end.unlisted
	close(g.ended)
	return len(g.end.killed) > 0
}

func (g *unixGuard) servedPID() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.served
}

func (g *unixGuard) settledProcesses() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.settledCount
}

// snapshotMembersLocked records the leader's session members while its session
// ID is still reserved, so members that outlive it can be swept. A listing that
// failed is no empty one: it is repeated for as long as an end may take, unless the
// command is being stopped, whose end lists again by itself.
func (g *unixGuard) snapshotMembersLocked(cmd *exec.Cmd) {
	if g.reaped {
		return
	}
	g.identifyLocked(cmd)
	if g.leader.PID <= 0 && cmd.Process != nil && cmd.SysProcAttr != nil && cmd.SysProcAttr.Setsid {
		// It still reserves its ID, by which the session can be listed all the same.
		g.leader = osprocess.Incarnation{PID: cmd.Process.Pid}
	}
	if g.leader.PID > 0 && !g.supervised {
		for deadline := time.Now().Add(g.ops.endLimit); ; {
			var members []osprocess.Incarnation
			members, g.snapshotErr = g.ops.sessionMembers(g.leader.PID)
			for _, inc := range members {
				if inc.PID != g.leader.PID {
					g.snapshot = appendIncarnation(g.snapshot, inc)
				}
			}
			if g.snapshotErr == nil || g.terminated || time.Now().After(deadline) {
				break
			}
			g.mu.Unlock()
			workcount.Polled(context.Background(), "exec.listSession")
			time.Sleep(sessionEndPoll)
			g.mu.Lock()
		}
		if len(g.snapshot) > 0 {
			trackReaperMembers(g.leader.PID, g.snapshot)
		}
	}
}

// terminate sends SIGTERM to the tree and arms a SIGKILL for whatever is still
// running after TerminateGrace. A second call is a no-op.
func (g *unixGuard) terminate(cmd *exec.Cmd) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.terminated {
		return
	}
	g.terminated = true
	if g.awaitingLaunch {
		g.heldTerminate = true
		g.timers.launch = g.ops.afterFunc(g.timers.launchGrace, func() { g.abandonLaunch(cmd) })
		return
	}
	g.deliverTerminateLocked(cmd)
	g.notifyStateLocked()
}

// abandonLaunch SIGKILLs a supervisor that has not reported its launch; the
// supervisor ignores SIGUSR2 until it installs handlers, so the hard path through
// signalSupervisor cannot stop it. Its PID and session stay reserved until the
// caller's Wait, and the startup report then reads EOF.
func (g *unixGuard) abandonLaunch(cmd *exec.Cmd) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.awaitingLaunch || cmd == nil || cmd.Process == nil {
		return
	}
	g.timers.launch = nil
	g.awaitingLaunch = false
	g.heldTerminate = false
	g.killAttempted = true
	leader := g.leader
	if leader.PID <= 0 {
		leader, _ = g.ops.incarnationOf(cmd.Process.Pid)
	}
	if leader.PID > 0 {
		_ = g.ops.signalGroup(leader, syscall.SIGKILL)
		if g.ops.signalProcess(leader, syscall.SIGKILL) == nil {
			g.leaderKillDelivered = true
		}
	}
	g.notifyStateLocked()
}

func (g *unixGuard) deliverTerminateLocked(cmd *exec.Cmd) {
	if g.timers.released {
		return
	}
	if g.signalLocked(cmd, syscall.SIGTERM).leader {
		g.leaderTermDelivered = true
	}
	if g.timers.kill != nil {
		g.timers.kill()
	}
	g.timers.kill = g.ops.afterFunc(TerminateGrace, func() { g.kill(cmd) })
}

func (g *unixGuard) kill(cmd *exec.Cmd) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.terminated = true
	g.killAttempted = true
	if g.timers.kill != nil {
		g.timers.kill()
		g.timers.kill = nil
	}
	if g.signalLocked(cmd, syscall.SIGKILL).leader {
		g.leaderKillDelivered = true
	}
	g.notifyStateLocked()
}

func (g *unixGuard) notifyStateLocked() {
	if g.stateChanged != nil {
		close(g.stateChanged)
		g.stateChanged = nil
	}
}

func (g *unixGuard) stateChanLocked() <-chan struct{} {
	if g.stateChanged == nil {
		g.stateChanged = make(chan struct{})
	}
	return g.stateChanged
}

func (g *unixGuard) leaderEndedLocked(cmd *exec.Cmd) bool {
	if g.reaped || cmd == nil || cmd.Process == nil {
		return true
	}
	// An exited leader, or one cmd.Wait reaped before reaped was set, needs no signal.
	return g.ops.exited(cmd.Process.Pid) || g.leader.Ended()
}

func (g *unixGuard) escalateLeaderLocked(cmd *exec.Cmd) bool {
	if cmd == nil || cmd.Process == nil {
		return true
	}
	g.killAttempted = true
	g.identifyLocked(cmd)
	leader, ok := g.ops.incarnationOf(cmd.Process.Pid)
	if !ok || (g.leader.PID > 0 && leader != g.leader) {
		return false
	}
	if g.supervised {
		g.leaderKillDelivered = g.ops.signalSupervisor(leader, true)
		return g.leaderKillDelivered
	}
	_ = g.ops.signalGroup(leader, syscall.SIGKILL)
	g.leaderKillDelivered = g.ops.signalProcess(leader, syscall.SIGKILL) == nil
	for _, inc := range g.snapshot {
		_ = g.ops.signalProcess(inc, syscall.SIGKILL)
	}
	return g.leaderKillDelivered
}

func (g *unixGuard) confirmEnding(cmd *exec.Cmd, waitDone <-chan struct{}) bool {
	for {
		g.mu.Lock()
		if g.leaderEndedLocked(cmd) || g.leaderKillDelivered {
			g.mu.Unlock()
			return true
		}
		if g.awaitingLaunch || (g.leaderTermDelivered && !g.killAttempted && g.timers.kill != nil && !g.timers.released) {
			ch := g.stateChanLocked()
			g.mu.Unlock()
			select {
			case <-waitDone:
				return true
			case <-ch:
				continue
			}
		}
		g.terminated = true
		if g.timers.kill != nil {
			g.timers.kill()
			g.timers.kill = nil
		}
		ok := g.escalateLeaderLocked(cmd)
		if !ok {
			ok = g.leaderEndedLocked(cmd)
		}
		g.notifyStateLocked()
		g.mu.Unlock()
		return ok
	}
}

// signalLocked delivers sig while holding g.mu, separating tree cleanup from
// proof that the leader itself accepted the signal. Before the leader is reaped,
// the group and session are reserved and signalled through verified incarnations.
// After the leader is reaped, only snapshotted member incarnations (plus any new
// session members discovered while a snapshot member stays in the session across
// the scan) are signalled. A SIGKILL then ends the session; before the reap, wait
// does that once the leader has exited.
func (g *unixGuard) signalLocked(cmd *exec.Cmd, sig syscall.Signal) signalDelivery {
	if g.timers.released || g.end != nil {
		return signalDelivery{} // settled, or the end signals whom it must
	}
	g.identifyLocked(cmd)
	if g.supervised {
		if g.reaped {
			return signalDelivery{}
		}
		leader := g.leader
		if leader.PID <= 0 {
			if cmd == nil || cmd.Process == nil {
				return signalDelivery{}
			}
			var ok bool
			leader, ok = g.ops.incarnationOf(cmd.Process.Pid)
			if !ok {
				return signalDelivery{}
			}
		}
		ok := g.ops.signalSupervisor(leader, sig == syscall.SIGKILL)
		return signalDelivery{any: ok, leader: ok}
	}
	if g.leader.PID <= 0 {
		if g.reaped || cmd == nil || cmd.Process == nil {
			return signalDelivery{}
		}
		inc, ok := g.ops.incarnationOf(cmd.Process.Pid)
		if !ok {
			return signalDelivery{}
		}
		ok = g.ops.signalProcess(inc, sig) == nil
		return signalDelivery{any: ok, leader: ok}
	}
	if !g.reaped {
		for _, inc := range g.scanSessionLocked(g.leaderAlive) {
			g.snapshot = appendIncarnation(g.snapshot, inc)
		}
		// Tree cleanup signals the process group and every snapshotted member;
		// only direct delivery to the leader proves the leader accepted sig.
		groupOK := g.ops.signalGroup(g.leader, sig) == nil
		leaderOK := g.ops.signalProcess(g.leader, sig) == nil
		membersOK := g.signalMembersLocked(sig)
		return signalDelivery{any: groupOK || leaderOK || membersOK, leader: leaderOK}
	}
	if sig == syscall.SIGKILL {
		return signalDelivery{any: g.endSessionLocked(false)}
	}
	if keeper, ok := g.ops.newSessionEnd(g.leader, false, nil).keeper(g.snapshot); ok {
		discovered := g.scanSessionLocked(func() bool { return g.ops.inSession(keeper, g.leader.PID) })
		if len(discovered) > 0 {
			trackReaperMembers(g.leader.PID, discovered)
			for _, inc := range discovered {
				g.snapshot = appendIncarnation(g.snapshot, inc)
			}
		}
	}
	return signalDelivery{any: g.signalMembersLocked(sig)}
}

// signalMembersLocked signals the known members and reports whether any took it.
func (g *unixGuard) signalMembersLocked(sig syscall.Signal) (delivered bool) {
	for _, inc := range g.snapshot {
		if g.ops.signalProcess(inc, sig) != nil {
			continue
		}
		delivered = true
		if sig == syscall.SIGTERM {
			g.asked = appendIncarnation(g.asked, inc)
		}
	}
	return delivered
}

func (g *unixGuard) leaderAlive() bool { return g.ops.phase(g.leader).Reserves() }

// scanSessionLocked lists the session without its leader if reserved still holds
// afterwards: until then the session ID named no other session.
func (g *unixGuard) scanSessionLocked(reserved func() bool) []osprocess.Incarnation {
	members, _ := g.ops.sessionMembers(g.leader.PID)
	if !reserved() {
		return nil
	}
	return slices.DeleteFunc(members, func(inc osprocess.Incarnation) bool { return inc.PID == g.leader.PID })
}

// endedLocked reports whether the session is known to hold no program any more,
// so that the companion need not track it.
func (g *unixGuard) endedLocked() bool {
	if g.end != nil {
		return g.sessionLeft == nil
	}
	if len(g.snapshot) == 0 {
		return g.snapshotErr == nil // listed while the leader reserved the session
	}
	return g.ops.newSessionEnd(g.leader, false, g.snapshot).lookAgain() == nil
}

func (g *unixGuard) release() error {
	g.mu.Lock()
	switch {
	case !g.terminated:
	case g.reaped && !g.supervised && g.leader.PID > 0:
		g.finishSessionLocked(false)
	default:
		g.signalLocked(nil, syscall.SIGKILL)
	}
	g.timers.released = true
	if g.timers.launch != nil {
		g.timers.launch()
		g.timers.launch = nil
	}
	if g.timers.kill != nil {
		g.timers.kill()
		g.timers.kill = nil
	}
	if g.sessionLeft != nil {
		g.sessionLeft = g.end.lookAgain()
	}
	untrack := g.untrack
	programs := slices.Concat(leftPrograms(g.sessionLeft), leftPrograms(g.launchLeft))
	// The companion stops looking only once nobody can be left. The programs that a
	// supervisor names may not be all of them.
	if g.supervised && g.launchLeft != nil || !g.supervised && !g.endedLocked() {
		untrack = nil
	}
	record := g.record
	g.notifyStateLocked()
	left := stopIncomplete(errors.Join(g.sessionLeft, g.launchLeft))
	g.mu.Unlock()
	if record != nil {
		for _, inc := range programs {
			if err := record(inc); err != nil && g.ops.phase(inc).MayRun() {
				slog.Warn("a program that a stop left running could not be recorded", "err", err)
			}
		}
	}
	if untrack != nil {
		untrack()
	}
	return left
}

func appendIncarnation(list []osprocess.Incarnation, candidate osprocess.Incarnation) []osprocess.Incarnation {
	for _, existing := range list {
		if existing == candidate {
			return list
		}
	}
	return append(list, candidate)
}

// relay preserves the requested payload signal without terminating its supervisor.
func (g *unixGuard) relay(cmd *exec.Cmd, sig syscall.Signal) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.supervised || g.leader.PID <= 0 || g.timers.released {
		return g.signalLocked(cmd, sig).any
	}
	delivered := false
	for _, inc := range g.scanSessionLocked(g.leaderAlive) {
		if g.ops.signalProcess(inc, sig) == nil {
			delivered = true
		}
	}
	return delivered
}
