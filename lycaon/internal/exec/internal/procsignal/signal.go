//go:build darwin || linux

package osprocess

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// refusal is why a signal to inc must not be sent when a look at it found phase.
// os.ErrProcessDone is kept for a proven end.
func (inc Incarnation) refusal(phase Phase) error {
	switch {
	case inc.PID <= 0 || inc.Start <= 0:
		return fmt.Errorf("signal a process without a recorded identity: %w", syscall.EINVAL)
	case phase == PhaseGone:
		return os.ErrProcessDone
	case phase == PhaseUnknown:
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
