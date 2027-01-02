//go:build darwin || linux

package main

import (
	"os/exec"
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
)

func TestEvaluationProcessAggregatesMembersExcludesUnrelatedAndHandlesLeaderExit(t *testing.T) {
	t.Parallel()

	leader := osprocess.Incarnation{PID: 5000, Start: 100}
	workerA := osprocess.Incarnation{PID: 5001, Start: 101}
	workerB := osprocess.Incarnation{PID: 5002, Start: 102}
	reusedPID := 5003
	uncertainPID := 5004

	leaderStillAlive := true
	var groupSignals []osprocess.Incarnation
	var procSignals []osprocess.Incarnation
	const (
		leaderRSS    int64 = 100 << 10
		workerARSS   int64 = 250 << 10
		workerBRSS   int64 = 400 << 10
		unrelatedRSS int64 = 900 << 10
	)

	ops := sessionIdentityOps{
		incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
			if pid == leader.PID {
				return leader, true
			}
			return osprocess.Incarnation{}, false
		},
		leaderAlive: func(inc osprocess.Incarnation) bool {
			return inc == leader && leaderStillAlive
		},
		sessionList: func(sid int) ([]int, osprocess.SessionListingStatus) {
			if sid != leader.PID {
				t.Fatalf("unexpected session id %d", sid)
			}
			return []int{leader.PID, workerA.PID, workerB.PID, reusedPID, uncertainPID}, osprocess.SessionListingIncomplete
		},
		inspectMember: func(pid, sid int) (osprocess.Incarnation, osprocess.SessionInspection) {
			if sid != leader.PID {
				t.Fatalf("unexpected sid %d", sid)
			}
			switch pid {
			case workerA.PID:
				return workerA, osprocess.SessionMemberVerified
			case workerB.PID:
				return workerB, osprocess.SessionMemberVerified
			case reusedPID:
				return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
			case uncertainPID:
				return osprocess.Incarnation{}, osprocess.SessionMemberUncertain
			default:
				return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
			}
		},
		signalGroup: func(inc osprocess.Incarnation, sig syscall.Signal) error {
			if sig != syscall.SIGKILL {
				t.Fatalf("unexpected group signal %v", sig)
			}
			groupSignals = append(groupSignals, inc)
			return nil
		},
		signalProc: func(inc osprocess.Incarnation, sig syscall.Signal) error {
			if sig != syscall.SIGKILL {
				t.Fatalf("unexpected proc signal %v", sig)
			}
			procSignals = append(procSignals, inc)
			return nil
		},
		groupEntries: func(group int) ([]groupProcessMemory, error) {
			if group != leader.PID {
				t.Fatalf("unexpected group %d", group)
			}
			return []groupProcessMemory{
				{PID: leader.PID, PGID: leader.PID, RSSBytes: leaderRSS},
				{PID: workerA.PID, PGID: leader.PID, RSSBytes: workerARSS},
				{PID: workerB.PID, PGID: leader.PID, RSSBytes: workerBRSS},
				// Unrelated process in another process group must be excluded from sum and count.
				{PID: 9999, PGID: 9999, RSSBytes: unrelatedRSS},
			}, nil
		},
	}

	proc, err := newEvaluationProcessWithOps(&exec.Cmd{}, ops)
	if err != nil {
		t.Fatalf("newEvaluationProcessWithOps: %v", err)
	}
	if err := proc.started(leader.PID); err != nil {
		t.Fatalf("started: %v", err)
	}

	// Sample exercises actual aggregation over distinctive per-member RSS values and excludes unrelated process.
	sample, err := proc.sample()
	if err != nil {
		t.Fatalf("sample: %v", err)
	}
	wantRSS := leaderRSS + workerARSS + workerBRSS
	if sample.Processes != 3 || sample.RSSBytes != wantRSS {
		t.Fatalf("sample = %+v, want Processes=3 RSSBytes=%d", sample, wantRSS)
	}
	if !slices.Equal(proc.members, []osprocess.Incarnation{workerA, workerB}) {
		t.Fatalf("members = %+v, want only verified [%+v, %+v]", proc.members, workerA, workerB)
	}
	if len(groupSignals) != 0 || len(procSignals) != 0 {
		t.Fatalf("sample issued signals: group=%+v proc=%+v", groupSignals, procSignals)
	}

	// Once leader is gone, sample must report no measurement rather than attributing a replacement group.
	leaderStillAlive = false
	deadSample, err := proc.sample()
	if err != nil {
		t.Fatalf("sample after leader exit: %v", err)
	}
	if deadSample != (processMemorySample{}) {
		t.Fatalf("sample after leader exit = %+v, want zero measurement", deadSample)
	}

	// Kill after leader exit must NOT signal the dead leader or its group, and MUST signal verified workers only.
	proc.kill()
	if len(groupSignals) != 0 {
		t.Fatalf("dead leader group should not be signaled: %+v", groupSignals)
	}
	if !slices.Equal(procSignals, []osprocess.Incarnation{workerA, workerB}) {
		t.Fatalf("kill after leader exit signaled %+v, want [%+v, %+v]", procSignals, workerA, workerB)
	}
}

func TestEvaluationProcessCancelCallbackSignalsGroupAndVerifiedMembers(t *testing.T) {
	t.Parallel()

	leader := osprocess.Incarnation{PID: 6000, Start: 200}
	worker := osprocess.Incarnation{PID: 6001, Start: 201}
	var groupSignals []osprocess.Incarnation
	var procSignals []osprocess.Incarnation

	ops := sessionIdentityOps{
		incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
			return leader, pid == leader.PID
		},
		leaderAlive: func(inc osprocess.Incarnation) bool { return inc == leader },
		sessionList: func(int) ([]int, osprocess.SessionListingStatus) {
			return []int{leader.PID, worker.PID}, osprocess.SessionListingComplete
		},
		inspectMember: func(pid, _ int) (osprocess.Incarnation, osprocess.SessionInspection) {
			if pid == worker.PID {
				return worker, osprocess.SessionMemberVerified
			}
			return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
		},
		signalGroup: func(inc osprocess.Incarnation, _ syscall.Signal) error {
			groupSignals = append(groupSignals, inc)
			return nil
		},
		signalProc: func(inc osprocess.Incarnation, _ syscall.Signal) error {
			procSignals = append(procSignals, inc)
			return nil
		},
		groupEntries: func(int) ([]groupProcessMemory, error) {
			return []groupProcessMemory{
				{PID: leader.PID, PGID: leader.PID, RSSBytes: 1 << 20},
				{PID: worker.PID, PGID: leader.PID, RSSBytes: 2 << 20},
			}, nil
		},
	}

	cmd := &exec.Cmd{}
	proc, err := newEvaluationProcessWithOps(cmd, ops)
	if err != nil {
		t.Fatalf("newEvaluationProcessWithOps: %v", err)
	}
	if cmd.Cancel == nil {
		t.Fatal("newEvaluationProcessWithOps did not install cmd.Cancel")
	}
	if err := proc.started(leader.PID); err != nil {
		t.Fatalf("started: %v", err)
	}
	if err := cmd.Cancel(); err != nil {
		t.Fatalf("cmd.Cancel: %v", err)
	}

	if !slices.Equal(groupSignals, []osprocess.Incarnation{leader}) {
		t.Fatalf("groupSignals = %+v, want [%+v]", groupSignals, leader)
	}
	if !slices.Equal(procSignals, []osprocess.Incarnation{leader, worker}) {
		t.Fatalf("procSignals = %+v, want [%+v, %+v]", procSignals, leader, worker)
	}
}

func TestEvaluationProcessLeaderExitMidObservationEnrollsNothingAndReportsNoSample(t *testing.T) {
	t.Parallel()

	leader := osprocess.Incarnation{PID: 7000, Start: 300}
	worker := osprocess.Incarnation{PID: 7001, Start: 301}
	alive := true

	ops := sessionIdentityOps{
		incarnationOf: func(pid int) (osprocess.Incarnation, bool) {
			return leader, pid == leader.PID
		},
		leaderAlive: func(inc osprocess.Incarnation) bool {
			return inc == leader && alive
		},
		sessionList: func(int) ([]int, osprocess.SessionListingStatus) {
			// Leader exits while session listing is in progress.
			alive = false
			return []int{leader.PID, worker.PID}, osprocess.SessionListingComplete
		},
		inspectMember: func(int, int) (osprocess.Incarnation, osprocess.SessionInspection) {
			t.Fatal("inspectMember must not run after leader generation ended")
			return osprocess.Incarnation{}, osprocess.SessionMemberAbsentOrReplaced
		},
		signalGroup: func(osprocess.Incarnation, syscall.Signal) error { return nil },
		signalProc:  func(osprocess.Incarnation, syscall.Signal) error { return nil },
		groupEntries: func(int) ([]groupProcessMemory, error) {
			t.Fatal("groupEntries must not run after leader exited")
			return nil, nil
		},
	}

	proc, err := newEvaluationProcessWithOps(&exec.Cmd{}, ops)
	if err != nil {
		t.Fatalf("newEvaluationProcessWithOps: %v", err)
	}
	_ = proc.started(leader.PID)
	sample, err := proc.sample()
	if err != nil {
		t.Fatalf("sample: %v", err)
	}
	if sample != (processMemorySample{}) {
		t.Fatalf("expected zero sample after leader exit, got %+v", sample)
	}
	if len(proc.members) != 0 {
		t.Fatalf("expected zero enrolled members after mid-observation leader exit, got %+v", proc.members)
	}
}
