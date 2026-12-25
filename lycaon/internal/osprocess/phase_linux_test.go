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
