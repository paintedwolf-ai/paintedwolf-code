//go:build linux

package osprocess

import (
	"errors"
	"io/fs"
	"syscall"
	"testing"
)

// A process that still answers has not gone, whatever /proc shows of it.
func TestAMissingRecordIsNoEndWhileTheProcessAnswers(t *testing.T) {
	inc := Incarnation{PID: 7, Start: 1}
	for _, lookup := range []error{fs.ErrNotExist, syscall.ESRCH, fs.ErrPermission, syscall.EMFILE} {
		for _, answers := range []bool{true, false} {
			got := phaseOf(inc, LinuxStat{}, lookup, func(int) bool { return answers })
			if got == PhaseGone && answers {
				t.Errorf("%v while the process answers reads as gone", lookup)
			}
			if got != PhaseGone && !got.MayRun() {
				t.Errorf("%v reads as phase %d, which claims to have seen the process", lookup, got)
			}
			if missing := errors.Is(lookup, fs.ErrNotExist) || errors.Is(lookup, syscall.ESRCH); missing && !answers && got != PhaseGone {
				t.Errorf("%v without an answer reads as phase %d, want gone", lookup, got)
			}
		}
	}
}

// Every state the kernel reports is read for what it still allows: a program
// that a debugger holds is as stopped as any other, and a dead one never runs.
func TestEveryLinuxStateHasItsPhase(t *testing.T) {
	inc := Incarnation{PID: 7, Start: 1}
	for states, want := range map[string]Phase{"RSDIKWP": PhaseRunning, "Tt": PhaseStopped, "ZXx": PhaseExited} {
		for _, state := range []byte(states) {
			record := LinuxStat{PID: inc.PID, StartTime: 1, State: state}
			if got := phaseOf(inc, record, nil, func(int) bool { return true }); got != want {
				t.Errorf("state %c reads as phase %d, want %d", state, got, want)
			}
		}
	}
}
