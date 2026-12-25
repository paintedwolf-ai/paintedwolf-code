//go:build darwin || linux

// Package procsignal sends signals to identified processes. It lies below
// internal/exec so that nothing else can end another program: whoever needs one
// ended asks exec, which looks whether it is.
package procsignal

import (
	"errors"
	"fmt"
	"os"
	"syscall"

	"github.com/lycaon/lycaon/internal/osprocess"
)

// ErrUnidentified means that a process may answer at the recorded PID and could
// not be compared with the recorded one. It proves nothing about either.
var ErrUnidentified = errors.New("the recorded process could not be identified")

// refusal is why a signal to inc must not be sent when a look at it found phase.
// os.ErrProcessDone is kept for a proven end.
func refusal(inc osprocess.Incarnation, phase osprocess.Phase) error {
	switch {
	case inc.PID <= 0 || inc.Start <= 0:
		return fmt.Errorf("signal a process without a recorded identity: %w", syscall.EINVAL)
	case phase == osprocess.PhaseGone:
		return os.ErrProcessDone
	case phase == osprocess.PhaseUnknown:
		return fmt.Errorf("signal process %d: %w", inc.PID, ErrUnidentified)
	}
	return nil
}

// delivery is the kernel's answer to a signal for a process identified before.
func delivery(err error) error {
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
