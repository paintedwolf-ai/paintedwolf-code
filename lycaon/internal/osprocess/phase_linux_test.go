//go:build linux

package osprocess

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"testing"
)

// A process that still answers has not gone, whatever /proc shows of it.
func TestAMissingRecordIsNoEndWhileTheProcessAnswers(t *testing.T) {
	inc := Incarnation{PID: 7, Start: 1}
	if got, err := identityOf(LinuxStat{PID: 7, StartTime: 1}, nil, nil); err != nil || got != inc {
		t.Errorf("a readable record names %v, %v, want %v", got, err, inc)
	}
	for _, lookup := range []error{fs.ErrNotExist, syscall.ESRCH, fs.ErrPermission, syscall.EMFILE} {
		for _, answers := range []bool{true, false} {
			if _, err := identityOf(LinuxStat{}, lookup, func() bool { return answers }); errors.Is(err, os.ErrProcessDone) == errors.Is(err, ErrUnidentified) || errors.Is(err, ErrUnidentified) && !errors.Is(err, lookup) {
				t.Errorf("%v identifies the process as %v", lookup, err)
			}
			got := phaseOf(inc, LinuxStat{}, lookup, func(int) bool { return answers })
			if got == PhaseGone && answers {
				t.Errorf("%v while the process answers reads as gone", lookup)
			}
			if got != PhaseGone && !got.MayRun() {
				t.Errorf("%v reads as phase %d, which claims to have seen the process", lookup, got)
			}
			if missing := lookup == fs.ErrNotExist || lookup == syscall.ESRCH; missing && !answers && got != PhaseGone {
				t.Errorf("%v without an answer reads as phase %d, want gone", lookup, got)
			}
		}
	}
}
