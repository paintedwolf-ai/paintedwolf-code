//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/lycaon/lycaon/internal/osprocess"
)

type groupProcessMemory struct {
	PID      int
	PGID     int
	RSSBytes int64
}

func aggregateGroupMemory(group int, entries []groupProcessMemory) processMemorySample {
	var sample processMemorySample
	for _, entry := range entries {
		if entry.PGID != group {
			continue
		}
		sample.RSSBytes += entry.RSSBytes
		sample.Processes++
	}
	return sample
}

func processGroupMemory(group int) (processMemorySample, error) {
	entries, err := processGroupEntries(group)
	if err != nil {
		return processMemorySample{}, err
	}
	return aggregateGroupMemory(group, entries), nil
}

type sessionIdentityOps struct {
	incarnationOf func(int) (osprocess.Incarnation, bool)
	leaderAlive   func(osprocess.Incarnation) bool
	sessionList   func(int) ([]int, osprocess.SessionListingStatus)
	inspectMember func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection)
	signalGroup   func(osprocess.Incarnation, syscall.Signal) error
	signalProc    func(osprocess.Incarnation, syscall.Signal) error
	groupEntries  func(int) ([]groupProcessMemory, error)
}

func defaultSessionIdentityOps() sessionIdentityOps {
	return sessionIdentityOps{
		incarnationOf: osprocess.IncarnationOf,
		leaderAlive:   func(inc osprocess.Incarnation) bool { return inc.Alive() },
		sessionList:   osprocess.SessionMembers,
		inspectMember: osprocess.InspectSessionMember,
		signalGroup:   osprocess.SignalGroup,
		signalProc:    osprocess.Signal,
		groupEntries:  processGroupEntries,
	}
}

type evaluationProcess struct {
	mu      sync.Mutex
	leader  osprocess.Incarnation
	members []osprocess.Incarnation
	cmd     *exec.Cmd
	ops     sessionIdentityOps
}

func newEvaluationProcess(cmd *exec.Cmd) (*evaluationProcess, error) {
	return newEvaluationProcessWithOps(cmd, defaultSessionIdentityOps())
}

func newEvaluationProcessWithOps(cmd *exec.Cmd, ops sessionIdentityOps) (*evaluationProcess, error) {
	process := &evaluationProcess{cmd: cmd, ops: ops}
	if cmd != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Cancel = func() error { process.kill(); return nil }
	}
	return process, nil
}

func (p *evaluationProcess) started(pid int) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if inc, ok := p.ops.incarnationOf(pid); ok {
		p.leader = inc
	} else {
		p.leader = osprocess.Incarnation{PID: pid}
	}
	p.snapshotSessionLocked()
	return nil
}

func (p *evaluationProcess) close() {}

func (p *evaluationProcess) kill() {
	p.mu.Lock()
	if p.leader.PID <= 0 && p.cmd != nil && p.cmd.Process != nil {
		if inc, ok := p.ops.incarnationOf(p.cmd.Process.Pid); ok {
			p.leader = inc
		}
	}
	if p.leader.PID <= 0 {
		p.mu.Unlock()
		return
	}
	leader := p.leader
	leaderAlive := p.ops.leaderAlive(leader)
	if leaderAlive {
		p.snapshotSessionLocked()
		leaderAlive = p.ops.leaderAlive(leader)
	}
	members := append([]osprocess.Incarnation(nil), p.members...)
	p.mu.Unlock()

	if leaderAlive {
		_ = p.ops.signalGroup(leader, syscall.SIGKILL)
		_ = p.ops.signalProc(leader, syscall.SIGKILL)
	}
	for _, member := range members {
		_ = p.ops.signalProc(member, syscall.SIGKILL)
	}
}

func (p *evaluationProcess) sample() (processMemorySample, error) {
	p.mu.Lock()
	leader := p.leader
	if leader.PID <= 0 || !p.ops.leaderAlive(leader) {
		p.mu.Unlock()
		return processMemorySample{}, nil
	}
	p.snapshotSessionLocked()
	if !p.ops.leaderAlive(leader) {
		p.mu.Unlock()
		return processMemorySample{}, nil
	}
	listEntries := p.ops.groupEntries
	p.mu.Unlock()

	entries, err := listEntries(leader.PID)
	if err != nil {
		return processMemorySample{}, err
	}
	if !p.ops.leaderAlive(leader) {
		return processMemorySample{}, nil
	}
	return aggregateGroupMemory(leader.PID, entries), nil
}

// snapshotSessionLocked discovers session members and remembers only those
// atomically verified against the live leader's session and generation.
// Signal decisions remain separate from identity discovery.
func (p *evaluationProcess) snapshotSessionLocked() {
	leader := p.leader
	if leader.PID <= 0 || !p.ops.leaderAlive(leader) {
		return
	}
	pids, _ := p.ops.sessionList(leader.PID)
	if !p.ops.leaderAlive(leader) {
		return
	}
	for _, pid := range pids {
		if pid <= 0 || pid == leader.PID {
			continue
		}
		inc, inspection := p.ops.inspectMember(pid, leader.PID)
		if inspection != osprocess.SessionMemberVerified {
			continue
		}
		if !p.ops.leaderAlive(leader) {
			return
		}
		seen := false
		for _, existing := range p.members {
			if existing == inc {
				seen = true
				break
			}
		}
		if !seen {
			p.members = append(p.members, inc)
		}
	}
}

func vanishedProcess(err error) bool { return os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) }
