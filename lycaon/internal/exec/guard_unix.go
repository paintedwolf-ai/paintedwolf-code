//go:build unix

package exec

import (
	"errors"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// DefaultBelowNormalNice is the nice value applied for ProcessPriorityBelowNormal.
const DefaultBelowNormalNice = 5

// supervisorLaunchGrace bounds how long a held termination waits for the
// supervisor's launch report. It covers a slow re-exec on a loaded host, and it
// keeps a supervisor that never reports from blocking a caller without a WaitDelay.
const supervisorLaunchGrace = 10 * time.Second

// processTable is the host's processes as cleanup sees and signals them.
type processTable struct {
	sessionMembers       func(int) ([]int, osprocess.SessionListingStatus)
	incarnationOf        func(int) (osprocess.Incarnation, bool)
	incarnationAlive     func(osprocess.Incarnation) bool
	inspectSessionMember func(int, int) (osprocess.Incarnation, osprocess.SessionInspection)
	signalProcess        func(osprocess.Incarnation, syscall.Signal) error
	signalSessionMember  func(osprocess.Incarnation, int, syscall.Signal) error
	signalGroup          func(osprocess.Incarnation, syscall.Signal) error
}

func hostProcessTable() processTable {
	return processTable{
		sessionMembers:       osprocess.SessionMembersChecked,
		incarnationOf:        osprocess.IncarnationOf,
		incarnationAlive:     osprocess.Incarnation.Alive,
		inspectSessionMember: osprocess.InspectSessionMember,
		signalProcess:        osprocess.Signal,
		signalSessionMember:  osprocess.SignalSessionMember,
		signalGroup:          osprocess.SignalGroup,
	}
}

type guardOps struct {
	processTable
	incarnationState func(osprocess.Incarnation) osprocess.ProcessState
	signalSupervisor func(osprocess.Incarnation, bool) bool
	// awaitExit reports whether it observed the leader's exit.
	awaitExit func(int) bool
	// exited reports, without blocking, whether the leader has exited.
	exited func(int) bool
	// afterFunc schedules a callback after d and returns its stop function.
	afterFunc func(time.Duration, func()) func() bool
	stopPoll  func(time.Duration)
	now       func() time.Time
}

func defaultGuardOps() guardOps {
	return guardOps{
		processTable:     hostProcessTable(),
		incarnationState: osprocess.StateOf,
		signalSupervisor: func(inc osprocess.Incarnation, hard bool) bool {
			return signalSupervisor(inc.PID, inc.Start, hard)
		},
		awaitExit: awaitLeaderExit,
		exited:    leaderExited,
		afterFunc: func(d time.Duration, fn func()) func() bool {
			timer := time.AfterFunc(d, fn)
			return timer.Stop
		},
		stopPoll: time.Sleep,
		now:      time.Now,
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
	snapshot     []osprocess.Incarnation
	served       int
	// terminated marks a tree that was asked to exit; release then sweeps
	// whatever outlived the leader.
	terminated bool
	// unresolved records that a post-reap kill sweep hit a delivery error,
	// stop-observation timeout, listing failure, or pass exhaustion; release
	// keeps reaper tracking active instead of untracking.
	unresolved bool
	// sweeping is non-nil while a post-reap kill sweep is in flight outside mu
	// and is closed once its snapshot and unresolved state are published.
	sweeping chan struct{}
	// reapedSwept records that a post-reap kill sweep has completed so release
	// does not start a redundant sweep after joining an admitted kill sweep.
	reapedSwept bool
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
		ops:         defaultGuardOps(),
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

func (g *unixGuard) onStarted(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	countLaunch(cmd)
	g.mu.Lock()
	g.supervised = commandSupervisor(cmd)
	g.recordProcessGroupLocked(cmd.Process.Pid)
	g.mu.Unlock()
	if err := g.confirmLaunch(cmd); err != nil {
		return err
	}
	if !g.belowNormal {
		return nil
	}
	// Below normal never raises priority: a child that inherited a higher nice
	// keeps it, and lowering a nice value needs privilege.
	nice, err := processNice(cmd.Process.Pid)
	if err == nil && nice < DefaultBelowNormalNice {
		err = syscall.Setpriority(syscall.PRIO_PROCESS, cmd.Process.Pid, DefaultBelowNormalNice)
	}
	if errors.Is(err, syscall.ESRCH) {
		// Fast children may exit before priority assignment.
		return nil
	}
	return err
}

// recordProcessGroupLocked stores the session leader's incarnation.
func (g *unixGuard) recordProcessGroupLocked(pid int) {
	pgid, err := syscall.Getpgid(pid)
	if err != nil || pgid != pid {
		return
	}
	inc, ok := g.ops.incarnationOf(pid)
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

// confirmLaunch reads the supervisor's launch report, then delivers a
// termination requested while the launch was unconfirmed.
func (g *unixGuard) confirmLaunch(cmd *exec.Cmd) error {
	served, err := supervisorLaunch(cmd)
	g.mu.Lock()
	g.served = served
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
	g.snapshotBeforeReap()
	if exited {
		g.mu.Lock()
		g.reaped = true
		g.notifyStateLocked()
		g.mu.Unlock()
	}
	ended, err := waitWithLaunchMark(cmd)
	g.mu.Lock()
	g.reaped = true
	g.settledCount = ended
	g.notifyStateLocked()
	g.mu.Unlock()
	return err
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

// snapshotBeforeReap records the leader's session members while its session ID
// is still reserved, so members that outlive it can be swept. It does not mark
// the leader reaped: a leader whose exit was not observed may still be running.
func (g *unixGuard) snapshotBeforeReap() {
	g.mu.Lock()
	if g.reaped {
		g.mu.Unlock()
		return
	}
	leader := g.leader
	supervised := g.supervised
	ops := g.ops
	g.mu.Unlock()
	if leader.PID <= 0 || supervised {
		return
	}

	discovered, unresolved := discoverBeforeReap(leader, ops)

	g.mu.Lock()
	defer g.mu.Unlock()
	for _, inc := range discovered {
		g.snapshot = appendIncarnation(g.snapshot, inc)
	}
	if len(g.snapshot) > 0 {
		trackReaperMembers(g.leader.PID, g.snapshot)
	}
	g.unresolved = g.unresolved || unresolved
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
	if g.timers.kill != nil {
		g.timers.kill()
		g.timers.kill = nil
	}
	if g.timers.released {
		ch := g.sweeping
		g.mu.Unlock()
		if ch != nil {
			<-ch
		}
		return
	}
	g.terminated = true
	g.killAttempted = true
	if !g.reaped || g.leader.PID <= 0 || g.supervised {
		if g.signalLocked(cmd, syscall.SIGKILL).leader {
			g.leaderKillDelivered = true
		}
		g.notifyStateLocked()
		g.mu.Unlock()
		return
	}
	g.notifyStateLocked()
	if ch := g.sweeping; ch != nil {
		g.mu.Unlock()
		<-ch
		return
	}
	done, leader, members, ops := g.admitReapedSweepLocked()
	g.mu.Unlock()
	g.finishReapedSweep(done, leader, members, ops)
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
		_ = g.ops.signalSessionMember(inc, leader.PID, syscall.SIGKILL)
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
// session members discovered while a snapshot member stays alive across the scan)
// are signalled.
func (g *unixGuard) signalLocked(cmd *exec.Cmd, sig syscall.Signal) signalDelivery {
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
		for _, inc := range g.scanSessionLocked(g.leader) {
			g.snapshot = appendIncarnation(g.snapshot, inc)
		}
		// Tree cleanup signals the process group and every snapshotted member;
		// only direct delivery to the leader proves the leader accepted sig.
		groupOK := g.ops.signalGroup(g.leader, sig) == nil
		leaderOK := g.ops.signalProcess(g.leader, sig) == nil
		anyOK := groupOK || leaderOK
		for _, inc := range g.snapshot {
			if g.ops.signalSessionMember(inc, g.leader.PID, sig) == nil {
				anyOK = true
			}
		}
		return signalDelivery{any: anyOK, leader: leaderOK}
	}
	if witness, ok := g.aliveSnapshotMemberLocked(); ok {
		discovered := g.scanSessionLocked(witness)
		if len(discovered) > 0 {
			trackReaperMembers(g.leader.PID, discovered)
			for _, inc := range discovered {
				g.snapshot = appendIncarnation(g.snapshot, inc)
			}
		}
	}
	anyOK := false
	for _, inc := range g.snapshot {
		if g.ops.signalSessionMember(inc, g.leader.PID, sig) == nil {
			anyOK = true
		}
	}
	return signalDelivery{any: anyOK}
}

func (g *unixGuard) scanSessionLocked(witness osprocess.Incarnation) []osprocess.Incarnation {
	members, _ := scanSession(g.leader.PID, witness, g.ops.processTable)
	return members
}

func (g *unixGuard) aliveSnapshotMemberLocked() (osprocess.Incarnation, bool) {
	for _, inc := range g.snapshot {
		if g.ops.incarnationAlive(inc) {
			return inc, true
		}
	}
	return osprocess.Incarnation{}, false
}

// release runs after the leader is reaped. A terminated tree gets one final
// sweep so nothing that outlived the leader survives the command.
func (g *unixGuard) release() {
	g.mu.Lock()
	g.timers.released = true
	if g.timers.launch != nil {
		g.timers.launch()
		g.timers.launch = nil
	}
	if g.timers.kill != nil {
		g.timers.kill()
		g.timers.kill = nil
	}
	if ch := g.sweeping; ch != nil {
		g.mu.Unlock()
		<-ch
		g.mu.Lock()
	}
	if g.terminated && g.reaped && g.leader.PID > 0 && !g.supervised && !g.reapedSwept {
		done, leader, members, ops := g.admitReapedSweepLocked()
		g.mu.Unlock()
		g.finishReapedSweep(done, leader, members, ops)
		g.mu.Lock()
	} else if g.terminated && (!g.reaped || g.leader.PID <= 0 || g.supervised) {
		g.signalLocked(nil, syscall.SIGKILL)
	}
	untrack := g.untrack
	if g.unresolved {
		untrack = nil
	} else if !g.terminated {
		if _, alive := g.aliveSnapshotMemberLocked(); alive {
			untrack = nil
		}
	}
	g.notifyStateLocked()
	if untrack != nil {
		g.untrack = nil
	}
	g.mu.Unlock()
	if untrack != nil {
		untrack()
	}
}

func hasIncarnation(list []osprocess.Incarnation, candidate osprocess.Incarnation) bool {
	for _, existing := range list {
		if existing == candidate {
			return true
		}
	}
	return false
}

func appendIncarnation(list []osprocess.Incarnation, candidate osprocess.Incarnation) []osprocess.Incarnation {
	if hasIncarnation(list, candidate) {
		return list
	}
	return append(list, candidate)
}

// relay preserves the requested payload signal without terminating its supervisor.
func (g *unixGuard) relay(cmd *exec.Cmd, sig syscall.Signal) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.supervised || g.leader.PID <= 0 {
		return g.signalLocked(cmd, sig).any
	}
	delivered := false
	for _, inc := range g.scanSessionLocked(g.leader) {
		if g.ops.signalSessionMember(inc, g.leader.PID, sig) == nil {
			delivered = true
		}
	}
	return delivered
}
