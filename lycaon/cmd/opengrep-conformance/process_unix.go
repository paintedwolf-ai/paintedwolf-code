//go:build darwin || linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"slices"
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

type sessionIdentityOps struct {
	incarnationOf func(int) (osprocess.Incarnation, bool)
	leaderAlive   func(osprocess.Incarnation) bool
	sessionList   func(int) ([]osprocess.Incarnation, error)
	signalGroup   func(osprocess.Incarnation, syscall.Signal) error
	signalProc    func(osprocess.Incarnation, syscall.Signal) error
	groupEntries  func(int) ([]groupProcessMemory, error)
}

func defaultSessionIdentityOps() sessionIdentityOps {
	return sessionIdentityOps{
		incarnationOf: osprocess.IncarnationOf,
		leaderAlive:   func(inc osprocess.Incarnation) bool { return inc.Alive() },
		sessionList:   osprocess.SessionMembers,
		signalGroup: func(leader osprocess.Incarnation, sig syscall.Signal) error {
			return signalRecorded(leader, -leader.PID, sig)
		},
		signalProc: func(inc osprocess.Incarnation, sig syscall.Signal) error {
			return signalRecorded(inc, inc.PID, sig)
		},
		groupEntries: processGroupEntries,
	}
}

// signalRecorded sends sig to target while inc still holds its PID.
func signalRecorded(inc osprocess.Incarnation, target int, sig syscall.Signal) error {
	if !inc.Phase().Reserves() {
		return os.ErrProcessDone
	}
	return syscall.Kill(target, sig)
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
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { process.kill(); return nil }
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
	if p.leader.PID <= 0 && p.cmd.Process != nil {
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

// snapshotSessionLocked remembers the members of the live leader's session. A
// listing can miss some; those it names are certain.
func (p *evaluationProcess) snapshotSessionLocked() {
	leader := p.leader
	if leader.PID <= 0 || !p.ops.leaderAlive(leader) {
		return
	}
	listed, _ := p.ops.sessionList(leader.PID)
	if !p.ops.leaderAlive(leader) {
		return
	}
	for _, member := range listed {
		if member.PID != leader.PID && !slices.Contains(p.members, member) {
			p.members = append(p.members, member)
		}
	}
}

func vanishedProcess(err error) bool { return os.IsNotExist(err) || errors.Is(err, syscall.ESRCH) }
