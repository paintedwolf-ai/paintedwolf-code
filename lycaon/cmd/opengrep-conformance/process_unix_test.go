//go:build darwin || linux

package main

import (
	"slices"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
)

func TestEvaluationProcessVerifiesMembersHandlesReuseUncertaintyAndLeaderExit(t *testing.T) {
	t.Parallel()

	leader := osprocess.Incarnation{PID: 5000, Start: 100}
	workerA := osprocess.Incarnation{PID: 5001, Start: 101}
	workerB := osprocess.Incarnation{PID: 5002, Start: 102}
	reusedPID := 5003
	uncertainPID := 5004

	leaderStillAlive := true
	var groupSignals []osprocess.Incarnation
	var procSignals []osprocess.Incarnation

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
				// PID was reused by an unrelated process outside the session.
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
		measureGroup: func(group int) (processMemorySample, error) {
			if group != leader.PID {
				t.Fatalf("unexpected group %d", group)
			}
			// Deterministic nonzero aggregate across leader + 2 verified workers.
			return processMemorySample{RSSBytes: 3 * (1 << 20), Processes: 3}, nil
		},
	}

	proc, err := newEvaluationProcessWithOps(nil, ops)
	if err != nil {
		t.Fatalf("newEvaluationProcessWithOps: %v", err)
	}
	if err := proc.started(leader.PID); err != nil {
		t.Fatalf("started: %v", err)
	}

	// Sample verifies nonzero aggregate accounting across all 3 members and records only verified incarnations.
	sample, err := proc.sample()
	if err != nil {
		t.Fatalf("sample: %v", err)
	}
	if sample.Processes != 3 || sample.RSSBytes <= 0 {
		t.Fatalf("expected nonzero 3-member aggregate sample, got %+v", sample)
	}
	if !proc.listingIncomplete || !proc.memberUncertain {
		t.Fatalf("expected incomplete listing (%v) and uncertain member (%v) to be accounted for", proc.listingIncomplete, proc.memberUncertain)
	}
	if !slices.Equal(proc.members, []osprocess.Incarnation{workerA, workerB}) {
		t.Fatalf("members = %+v, want only verified [%+v, %+v]", proc.members, workerA, workerB)
	}
	// Identity discovery during sample must never issue signals.
	if len(groupSignals) != 0 || len(procSignals) != 0 {
		t.Fatalf("sample issued signals: group=%+v proc=%+v", groupSignals, procSignals)
	}

	// Simulate leader exiting before kill (independent of any stdin EOF):
	// kill must NOT signal the dead leader or its group, and MUST still signal
	// previously verified non-leader workers (and NEVER reused/uncertain PIDs).
	leaderStillAlive = false
	proc.kill()

	if len(groupSignals) != 0 {
		t.Fatalf("dead leader group should not be signaled: %+v", groupSignals)
	}
	if !slices.Equal(procSignals, []osprocess.Incarnation{workerA, workerB}) {
		t.Fatalf("kill after leader exit signaled %+v, want [%+v, %+v]", procSignals, workerA, workerB)
	}
}

func TestEvaluationProcessCancellationWithLiveLeaderSignalsGroupAndVerifiedMembers(t *testing.T) {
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
		measureGroup: func(int) (processMemorySample, error) {
			return processMemorySample{RSSBytes: 2 << 20, Processes: 2}, nil
		},
	}

	proc, err := newEvaluationProcessWithOps(nil, ops)
	if err != nil {
		t.Fatalf("newEvaluationProcessWithOps: %v", err)
	}
	_ = proc.started(leader.PID)
	proc.kill()

	if !slices.Equal(groupSignals, []osprocess.Incarnation{leader}) {
		t.Fatalf("groupSignals = %+v, want [%+v]", groupSignals, leader)
	}
	if !slices.Equal(procSignals, []osprocess.Incarnation{leader, worker}) {
		t.Fatalf("procSignals = %+v, want [%+v, %+v]", procSignals, leader, worker)
	}
}

func TestEvaluationProcessLeaderExitMidObservationEnrollsNothing(t *testing.T) {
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
		measureGroup: func(int) (processMemorySample, error) {
			return processMemorySample{RSSBytes: 0, Processes: 0}, nil
		},
	}

	proc, err := newEvaluationProcessWithOps(nil, ops)
	if err != nil {
		t.Fatalf("newEvaluationProcessWithOps: %v", err)
	}
	_ = proc.started(leader.PID)
	_, _ = proc.sample()
	if len(proc.members) != 0 {
		t.Fatalf("expected zero enrolled members after mid-observation leader exit, got %+v", proc.members)
	}
}
